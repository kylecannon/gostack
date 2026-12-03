#!/usr/bin/env python3
"""Derives, per service gostack builds, the operations LocalStack Community
implements, into parity/features-localstack.json, which parity/features.py
reads for the LocalStack columns of docs/features.md.

    python3 parity/localstack_operations.py write [--localstack DIR]

`make features-localstack` runs it. It reads the LocalStack checkout at
DIR (default ../localstack, or next to the main checkout from a linked
worktree) at the commit specs/SOURCES.lock pins, through `git show`, so local
edits never count; and specs/moto/IMPLEMENTATION_COVERAGE.md, held to its
SOURCES.lock hash. Standard library only; nothing of LocalStack is imported or
run, its Python is only parsed.

LocalStack implements an operation when the provider class its default
registration in services/providers.py builds handles it: a method with
@handler, or one overriding a method of the service's generated *Api class,
unless all it does is raise NotImplementedError.
Where that registration wraps the provider in MotoFallbackDispatcher, an
operation the provider leaves alone is implemented when moto's coverage file
ticks it. An operation the registration forwards elsewhere (DynamoDB's
HttpFallbackDispatcher to DynamoDB Local) is not counted.
"""

from __future__ import annotations

import argparse
import ast
import hashlib
import json
import re
import subprocess
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
OUT = ROOT / "parity" / "features-localstack.json"
SOURCES_LOCK = ROOT / "specs" / "SOURCES.lock"
MOTO_COVERAGE_PATH = "moto/IMPLEMENTATION_COVERAGE.md"
MOTO_COVERAGE = ROOT / "specs" / MOTO_COVERAGE_PATH
LS_SRC = "localstack-core/localstack"

# The services gostack registers. parity/features.py refuses a registered
# service missing from the JSON, so a new service is added here first.
SERVICES = ("dynamodb", "dynamodbstreams", "kms", "s3", "secretsmanager", "sns", "sqs", "ssm", "sts")

# Bases a provider class may have besides its *Api class: none of them holds a
# handler, so the class body is every handler the provider adds.
PLAIN_BASES = {"ServiceLifecycleHook", "ABC"}

MOTO = "moto"
FORWARDED = "forwarded"
NONE = "none"
FALLBACKS = {"MotoFallbackDispatcher": MOTO, "HttpFallbackDispatcher": FORWARDED}

MOTO_ROW = re.compile(r"^- \[([ X])\] ([a-z0-9_]+)\s*$")


class DeriveError(Exception):
    """LocalStack's code is not shaped as this script reads it."""


def lock_records() -> dict[str, str]:
    records, files = {}, {}
    for line in SOURCES_LOCK.read_text(encoding="utf-8").splitlines():
        fields = line.split()
        if len(fields) == 2:
            records[fields[0]] = fields[1]
        elif len(fields) == 3 and fields[0] == "file":
            files[fields[2]] = fields[1]
    records["moto_coverage_sha256"] = files.get(MOTO_COVERAGE_PATH, "")
    return records


def default_checkout() -> Path:
    here = ROOT.parent / "localstack"
    if here.is_dir():
        return here
    common = subprocess.run(
        ["git", "-C", str(ROOT), "rev-parse", "--path-format=absolute", "--git-common-dir"],
        check=True, capture_output=True, text=True,
    ).stdout.strip()
    return Path(common).parent.parent / "localstack"


def handler_name(decorator: ast.expr) -> str | None:
    """The operation of a `@handler("Operation", ...)` decorator."""
    if (
        isinstance(decorator, ast.Call)
        and isinstance(decorator.func, ast.Name)
        and decorator.func.id == "handler"
        and decorator.args
        and isinstance(decorator.args[0], ast.Constant)
    ):
        return decorator.args[0].value
    return None


def class_named(tree: ast.Module, name: str, where: str) -> ast.ClassDef:
    found = [node for node in tree.body if isinstance(node, ast.ClassDef) and node.name == name]
    if len(found) != 1:
        raise DeriveError(f"{where}: {len(found)} classes named {name}")
    return found[0]


def registration(providers: ast.Module, service: str) -> tuple[str, str, str]:
    """The provider module, class and fallback of the service's default
    registration in services/providers.py."""
    for node in providers.body:
        if not isinstance(node, ast.FunctionDef):
            continue
        for decorator in node.decorator_list:
            if not (isinstance(decorator, ast.Call) and getattr(decorator.func, "id", None) == "aws_provider"):
                continue
            keywords = {kw.arg: kw.value.value for kw in decorator.keywords if isinstance(kw.value, ast.Constant)}
            if keywords.get("api", node.name) != service or keywords.get("name", "default") != "default":
                continue
            imports = {
                alias.name: stmt.module
                for stmt in ast.walk(node)
                if isinstance(stmt, ast.ImportFrom)
                for alias in stmt.names
            }
            names = {n.id for n in ast.walk(node) if isinstance(n, ast.Name)}
            built = [
                stmt.value.func.id
                for stmt in node.body
                if isinstance(stmt, ast.Assign)
                and any(isinstance(t, ast.Name) and t.id == "provider" for t in stmt.targets)
                and isinstance(stmt.value, ast.Call)
                and isinstance(stmt.value.func, ast.Name)
            ]
            if len(built) != 1 or built[0] not in imports:
                raise DeriveError(f"providers.py {node.name}: no single imported provider class")
            fallbacks = sorted({FALLBACKS[name] for name in names if name in FALLBACKS})
            if len(fallbacks) > 1:
                raise DeriveError(f"providers.py {node.name}: more than one fallback")
            return imports[built[0]], built[0], fallbacks[0] if fallbacks else NONE
    raise DeriveError(f"providers.py: no default registration for {service}")


def api_handlers(source: str, service: str) -> dict[str, str]:
    """Method name to operation for the service's generated *Api class."""
    tree = ast.parse(source)
    classes = [node for node in tree.body if isinstance(node, ast.ClassDef) and node.name.endswith("Api")]
    if len(classes) != 1:
        raise DeriveError(f"aws/api/{service}: {len(classes)} *Api classes")
    methods = {}
    for node in classes[0].body:
        if isinstance(node, ast.FunctionDef):
            operations = [op for d in node.decorator_list if (op := handler_name(d))]
            if operations:
                methods[node.name] = operations[0]
    if not methods:
        raise DeriveError(f"aws/api/{service}: no @handler methods")
    return methods


def only_raises_not_implemented(function: ast.FunctionDef | ast.AsyncFunctionDef) -> bool:
    """Whether the method's body, past its docstring, is `raise
    NotImplementedError`: the generated stub again, which the dispatcher treats
    as no handler (it answers NotImplemented, or falls back)."""
    body = function.body
    if body and isinstance(body[0], ast.Expr) and isinstance(body[0].value, ast.Constant) and isinstance(body[0].value.value, str):
        body = body[1:]
    if len(body) != 1 or not isinstance(body[0], ast.Raise) or body[0].exc is None:
        return False
    exc = body[0].exc.func if isinstance(body[0].exc, ast.Call) else body[0].exc
    return isinstance(exc, ast.Name) and exc.id == "NotImplementedError"


def provider_handlers(source: str, cls: str, api_class: str, api: dict[str, str], where: str) -> set[str]:
    """The operations the provider class handles itself. A method that only
    raises NotImplementedError handles nothing."""
    node = class_named(ast.parse(source), cls, where)
    bases = {ast.unparse(base) for base in node.bases}
    if api_class not in bases or bases - {api_class} - PLAIN_BASES:
        raise DeriveError(f"{where} {cls}: bases {sorted(bases)} are not {api_class} and {sorted(PLAIN_BASES)}")
    handled = set()
    for item in node.body:
        if not isinstance(item, (ast.FunctionDef, ast.AsyncFunctionDef)) or only_raises_not_implemented(item):
            continue
        operations = [op for d in item.decorator_list if (op := handler_name(d))]
        if operations:
            handled.add(operations[0])
        elif item.name in api:
            handled.add(api[item.name])
    unknown = handled - set(api.values())
    if unknown:
        raise DeriveError(f"{where} {cls}: handlers for operations the API lacks: {sorted(unknown)}")
    return handled


def moto_sections(text: str) -> dict[str, dict[str, bool]]:
    """Per moto service, each operation (snake case) and whether it is ticked."""
    sections: dict[str, dict[str, bool]] = {}
    current = None
    for line in text.splitlines():
        if line.startswith("## "):
            current = sections.setdefault(line[3:].strip(), {})
            continue
        match = MOTO_ROW.match(line)
        if match and current is not None:
            current[match.group(2)] = match.group(1) == "X"
    return sections


def moto_ticked(section: dict[str, bool], api: dict[str, str], service: str) -> set[str]:
    """The operations moto ticks, named by the API. A row naming no operation of
    the API is refused, so a renamed operation is not silently dropped."""
    unknown = sorted(set(section) - set(api))
    if unknown:
        raise DeriveError(f"moto {service}: rows naming no operation of the API: {unknown}")
    return {api[name] for name, ticked in section.items() if ticked}


def derive(checkout: Path) -> dict:
    records = lock_records()
    sha = records.get("localstack_sha", "")
    coverage = MOTO_COVERAGE.read_bytes()
    if hashlib.sha256(coverage).hexdigest() != records["moto_coverage_sha256"]:
        raise DeriveError(f"{MOTO_COVERAGE} does not match its SOURCES.lock hash; run scripts/vendor-specs.sh")

    def show(path: str) -> str:
        done = subprocess.run(["git", "-C", str(checkout), "show", f"{sha}:{LS_SRC}/{path}"], capture_output=True, text=True)
        if done.returncode != 0:
            raise DeriveError(f"{checkout}: cannot read {path} at {sha}: {done.stderr.strip()}")
        return done.stdout

    providers = ast.parse(show("services/providers.py"))
    moto = moto_sections(coverage.decode("utf-8"))
    services = {}
    for service in SERVICES:
        module, cls, fallback = registration(providers, service)
        api_source = show(f"aws/api/{service}/__init__.py")
        api = api_handlers(api_source, service)
        api_class = next(n.name for n in ast.parse(api_source).body if isinstance(n, ast.ClassDef) and n.name.endswith("Api"))
        provider_path = module.removeprefix("localstack.").replace(".", "/") + ".py"
        handled = provider_handlers(show(provider_path), cls, api_class, api, provider_path)
        from_moto: set[str] = set()
        if fallback == MOTO:
            if service not in moto:
                raise DeriveError(f"moto coverage has no section {service}")
            from_moto = moto_ticked(moto[service], api, service) - handled
        services[service] = {
            "provider": f"{module}.{cls}",
            "fallback": fallback,
            "operations": sorted(api.values()),
            "handled": sorted(handled),
            "moto": sorted(from_moto),
        }
    return {
        "localstack_sha": sha,
        "moto_ext_version": records.get("moto_ext_version", ""),
        "moto_commit": records.get("moto_commit", ""),
        "services": services,
    }


def text(document: dict) -> str:
    return json.dumps(document, indent=2, sort_keys=True) + "\n"


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("command", choices=("write",))
    parser.add_argument("--localstack", type=Path, default=None, help="the LocalStack checkout")
    parser.add_argument("--out", type=Path, default=OUT)
    args = parser.parse_args()
    try:
        derived = text(derive(args.localstack or default_checkout()))
    except DeriveError as error:
        raise SystemExit(f"localstack_operations: {error}") from error
    args.out.write_text(derived, encoding="utf-8")
    print(f"wrote {args.out}")


if __name__ == "__main__":
    main()
