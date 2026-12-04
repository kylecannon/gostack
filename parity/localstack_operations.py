#!/usr/bin/env python3
"""Derives, per service gostack builds, the operations LocalStack Community
implements, into parity/features-localstack.json, which parity/features.py
reads for the LocalStack columns of docs/features.md.

    python3 parity/localstack_operations.py write [--localstack DIR]
    python3 parity/localstack_operations.py check [--localstack DIR]

`make features-localstack` runs write and `make features-localstack-check`
runs check, which fails when the committed file is not what the pinned sources
derive. Both read the LocalStack checkout at DIR (default ../localstack, or
next to the main checkout from a linked worktree) at the commit
specs/SOURCES.lock pins, through `git show`, so local edits never count; and
specs/moto/IMPLEMENTATION_COVERAGE.md, held to its SOURCES.lock hash. Standard
library only; nothing of LocalStack is imported or run, its Python is only
parsed.

LocalStack implements an operation when the provider class its default
registration in services/providers.py builds handles it: a method with
@handler, or one overriding a method of the service's generated *Api class.
These handle nothing:
- a stub, whose body (past its docstring and any logging calls) only raises
  NotImplementedError or NotImplementedAvoidFallbackError;
- a pass to moto, whose body only returns call_moto's answer after statements
  that neither return nor call moto (argument checks), when moto's coverage
  file does not tick the operation: moto then lacks it and LocalStack answers
  501. Its operation is listed under `moto_lacks`.
Where that registration wraps the provider in MotoFallbackDispatcher, an
operation the provider leaves alone, or stubs with NotImplementedError, is
implemented when moto's coverage file ticks it. An operation the registration
forwards elsewhere (DynamoDB's HttpFallbackDispatcher to DynamoDB Local) is
listed under `forwarded` and not counted.
"""

from __future__ import annotations

import argparse
import ast
import hashlib
import json
import re
import subprocess
import sys
from collections.abc import Callable
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
OUT = ROOT / "parity" / "features-localstack.json"
SOURCES_LOCK = ROOT / "specs" / "SOURCES.lock"
MOTO_COVERAGE_PATH = "moto/IMPLEMENTATION_COVERAGE.md"
MOTO_COVERAGE = ROOT / "specs" / MOTO_COVERAGE_PATH
LS_SRC = "localstack-core/localstack"

# The services gostack registers. parity/features.py refuses a registered
# service missing from the JSON, so a new service is added here first.
SERVICES = ("dynamodb", "dynamodbstreams", "iam", "kms", "lambda", "logs", "s3", "secretsmanager", "ses", "sns", "sqs", "ssm", "stepfunctions", "sts")

# The aws/api package of a service whose name is a Python keyword.
API_PACKAGES = {"lambda": "lambda_"}

# Bases a provider class may have besides its *Api class: none of them holds a
# handler, so the class body is every handler the provider adds.
PLAIN_BASES = {"ServiceLifecycleHook", "ABC"}

MOTO = "moto"
FORWARDED = "forwarded"
NONE = "none"
FALLBACKS = {"MotoFallbackDispatcher": MOTO, "HttpFallbackDispatcher": FORWARDED}

# The exceptions a stub raises. The second also stops a fallback from answering.
STUB_ERRORS = {"NotImplementedError", "NotImplementedAvoidFallbackError"}
AVOID_FALLBACK = "NotImplementedAvoidFallbackError"
LOG_METHODS = {"debug", "info", "warning", "warn", "error", "exception", "critical"}
MOTO_CALLS = {"call_moto", "call_moto_with_request"}

SHA = re.compile(r"^[0-9a-f]{40}$")
MOTO_ROW = re.compile(r"^- \[([ X])\] ([a-z0-9_]+)$")
MOTO_FRAME = re.compile(r"^(<details>|</details>|<summary>\d+% implemented</summary>)$")


class DeriveError(Exception):
    """LocalStack's code is not shaped as this script reads it."""


def lock_records(path: Path = SOURCES_LOCK) -> dict[str, str]:
    records, files = {}, {}
    for line in path.read_text(encoding="utf-8").splitlines():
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
        check=False, capture_output=True, text=True,
    ).stdout.strip()
    return Path(common).parent.parent / "localstack" if common else here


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


def fallback_of(factory: ast.expr | None, where: str) -> str:
    """The fallback a `dispatch_table_factory` argument names: none when there
    is no argument, the fallback of a bare dispatcher name or of a lambda that
    calls one. Anything else is refused, since it may answer for operations the
    count would miss."""
    if factory is None:
        return NONE
    if isinstance(factory, ast.Lambda):
        factory = factory.body.func if isinstance(factory.body, ast.Call) else factory.body
    if isinstance(factory, ast.Name) and factory.id in FALLBACKS:
        return FALLBACKS[factory.id]
    raise DeriveError(f"{where}: unknown dispatch_table_factory {ast.unparse(factory)}")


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
            where = f"providers.py {node.name}"
            imports = {
                alias.name: stmt.module
                for stmt in ast.walk(node)
                if isinstance(stmt, ast.ImportFrom)
                for alias in stmt.names
            }
            built = [
                stmt.value.func.id
                for stmt in node.body
                if isinstance(stmt, ast.Assign)
                and any(isinstance(t, ast.Name) and t.id == "provider" for t in stmt.targets)
                and isinstance(stmt.value, ast.Call)
                and isinstance(stmt.value.func, ast.Name)
            ]
            if len(built) != 1 or built[0] not in imports:
                raise DeriveError(f"{where}: no single imported provider class")
            services = [
                call
                for call in ast.walk(node)
                if isinstance(call, ast.Call)
                and isinstance(call.func, ast.Attribute)
                and call.func.attr == "for_provider"
                and isinstance(call.func.value, ast.Name)
                and call.func.value.id == "Service"
            ]
            if len(services) != 1:
                raise DeriveError(f"{where}: {len(services)} Service.for_provider calls")
            factory = next((kw.value for kw in services[0].keywords if kw.arg == "dispatch_table_factory"), None)
            return imports[built[0]], built[0], fallback_of(factory, where)
    raise DeriveError(f"providers.py: no default registration for {service}")


def api_class(source: str, service: str) -> tuple[str, dict[str, str]]:
    """The name of the service's generated *Api class, and its method names
    mapped to their operations."""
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
    return classes[0].name, methods


def body_of(function: ast.FunctionDef | ast.AsyncFunctionDef) -> list[ast.stmt]:
    """The method's statements past its docstring."""
    body = function.body
    if body and isinstance(body[0], ast.Expr) and isinstance(body[0].value, ast.Constant) and isinstance(body[0].value.value, str):
        return body[1:]
    return body


def is_log_call(statement: ast.stmt) -> bool:
    return (
        isinstance(statement, ast.Expr)
        and isinstance(statement.value, ast.Call)
        and isinstance(statement.value.func, ast.Attribute)
        and statement.value.func.attr in LOG_METHODS
    )


def stub_error(function: ast.FunctionDef | ast.AsyncFunctionDef) -> str | None:
    """The exception a stub raises, or None when the method is no stub. A stub's
    body, past its docstring and any logging calls, is one `raise` of
    NotImplementedError or NotImplementedAvoidFallbackError: the generated stub
    again, which the dispatcher treats as no handler."""
    body = body_of(function)
    while body and is_log_call(body[0]):
        body = body[1:]
    if len(body) != 1 or not isinstance(body[0], ast.Raise) or body[0].exc is None:
        return None
    exc = body[0].exc.func if isinstance(body[0].exc, ast.Call) else body[0].exc
    if isinstance(exc, ast.Name) and exc.id in STUB_ERRORS:
        return exc.id
    return None


def calls_moto(node: ast.AST) -> bool:
    return any(
        isinstance(call, ast.Call) and isinstance(call.func, ast.Name) and call.func.id in MOTO_CALLS
        for call in ast.walk(node)
    )


def is_moto_answer(value: ast.expr | None) -> bool:
    """`call_moto(...)`, or a response built from nothing but it:
    `Result(**call_moto(...))`."""
    if not isinstance(value, ast.Call):
        return False
    if isinstance(value.func, ast.Name) and value.func.id in MOTO_CALLS:
        return True
    return (
        not value.args
        and len(value.keywords) == 1
        and value.keywords[0].arg is None
        and is_moto_answer(value.keywords[0].value)
    )


def passes_to_moto(function: ast.FunctionDef | ast.AsyncFunctionDef) -> bool:
    """Whether the method only passes the call to moto: its last statement
    returns moto's answer and no statement before it returns or calls moto.
    The statements before it can only refuse the request (argument checks) or
    adjust it, so when moto lacks the operation, so does the handler."""
    body = body_of(function)
    if not body or not isinstance(body[-1], ast.Return) or not is_moto_answer(body[-1].value):
        return False
    return not any(isinstance(n, ast.Return) or calls_moto(n) for stmt in body[:-1] for n in ast.walk(stmt))


def provider_methods(source: str, cls: str, api_cls: str, api: dict[str, str], where: str) -> dict[str, str]:
    """Each operation the provider class has a method for, and what the method
    is: "handled", "moto" (it only passes the call to moto), "stub" or "avoid"
    (a stub that keeps a fallback from answering)."""
    node = class_named(ast.parse(source), cls, where)
    bases = {ast.unparse(base) for base in node.bases}
    if api_cls not in bases or bases - {api_cls} - PLAIN_BASES:
        raise DeriveError(f"{where} {cls}: bases {sorted(bases)} are not {api_cls} and {sorted(PLAIN_BASES)}")
    methods = {}
    for item in node.body:
        if not isinstance(item, (ast.FunctionDef, ast.AsyncFunctionDef)):
            continue
        operations = [op for d in item.decorator_list if (op := handler_name(d))]
        operation = operations[0] if operations else api.get(item.name)
        if operation is None:
            continue
        error = stub_error(item)
        if error == AVOID_FALLBACK:
            methods[operation] = "avoid"
        elif error:
            methods[operation] = "stub"
        elif passes_to_moto(item):
            methods[operation] = "moto"
        else:
            methods[operation] = "handled"
    unknown = set(methods) - set(api.values())
    if unknown:
        raise DeriveError(f"{where} {cls}: handlers for operations the API lacks: {sorted(unknown)}")
    return methods


def moto_section(text: str, service: str) -> dict[str, bool]:
    """Each operation (snake case) of the service's section of moto's coverage
    file and whether it is ticked. Every non-blank line of the section is a row
    or the <details> frame around them, and there is at least one row."""
    lines, found = [], 0
    current = False
    for line in text.splitlines():
        if line.startswith("## "):
            current = line[3:].strip() == service
            found += current
        elif current:
            lines.append(line)
    if found != 1:
        raise DeriveError(f"moto coverage has {found} sections {service}")
    rows: dict[str, bool] = {}
    for line in lines:
        if not line.strip() or MOTO_FRAME.match(line):
            continue
        match = MOTO_ROW.match(line)
        if match is None:
            raise DeriveError(f"moto coverage {service}: not a row: {line!r}")
        rows[match.group(2)] = match.group(1) == "X"
    if not rows:
        raise DeriveError(f"moto coverage {service}: no rows")
    return rows


def moto_ticked(section: dict[str, bool], api: dict[str, str], service: str) -> set[str]:
    """The operations moto ticks, named by the API. A row naming no operation of
    the API is refused, so a renamed operation is not silently dropped."""
    unknown = sorted(set(section) - set(api))
    if unknown:
        raise DeriveError(f"moto {service}: rows naming no operation of the API: {unknown}")
    return {api[name] for name, ticked in section.items() if ticked}


def derive_from(show: Callable[[str], str], coverage: str, services: tuple[str, ...] = SERVICES) -> dict[str, dict]:
    """Per service, what LocalStack implements, read through show(path), which
    returns a file of localstack-core/localstack at the pinned commit, and the
    text of moto's coverage file."""
    providers = ast.parse(show("services/providers.py"))
    derived = {}
    for service in services:
        module, cls, fallback = registration(providers, service)
        api_cls, api = api_class(show(f"aws/api/{API_PACKAGES.get(service, service)}/__init__.py"), service)
        provider_path = module.removeprefix("localstack.").replace(".", "/") + ".py"
        methods = provider_methods(show(provider_path), cls, api_cls, api, provider_path)
        passed = {op for op, kind in methods.items() if kind == "moto"}
        ticked: set[str] = set()
        if fallback == MOTO or passed:
            ticked = moto_ticked(moto_section(coverage, service), api, service)
        handled = {op for op, kind in methods.items() if kind == "handled"} | (passed & ticked)
        # The fallback answers what the provider leaves alone or stubs, but not
        # a NotImplementedAvoidFallbackError stub.
        left = {op for op in api.values() if methods.get(op, "stub") == "stub"}
        derived[service] = {
            "provider": f"{module}.{cls}",
            "fallback": fallback,
            "operations": sorted(api.values()),
            "handled": sorted(handled),
            "moto": sorted(ticked & left) if fallback == MOTO else [],
            "moto_lacks": sorted(passed - ticked),
            "forwarded": sorted(left) if fallback == FORWARDED else [],
        }
    return derived


def derive(checkout: Path) -> dict:
    records = lock_records()
    sha = records.get("localstack_sha", "")
    if not SHA.match(sha):
        raise DeriveError(f"{SOURCES_LOCK} has no full localstack_sha (got {sha!r}); run scripts/vendor-specs.sh")
    coverage = MOTO_COVERAGE.read_bytes()
    if hashlib.sha256(coverage).hexdigest() != records["moto_coverage_sha256"]:
        raise DeriveError(f"{MOTO_COVERAGE} does not match its SOURCES.lock hash; run scripts/vendor-specs.sh")

    def show(path: str) -> str:
        done = subprocess.run(["git", "-C", str(checkout), "show", f"{sha}:{LS_SRC}/{path}"], capture_output=True, text=True)
        if done.returncode != 0:
            raise DeriveError(f"{checkout}: cannot read {path} at {sha}: {done.stderr.strip()}")
        return done.stdout

    return {
        "localstack_sha": sha,
        "moto_ext_version": records.get("moto_ext_version", ""),
        "moto_commit": records.get("moto_commit", ""),
        "services": derive_from(show, coverage.decode("utf-8")),
    }


def text(document: dict) -> str:
    return json.dumps(document, indent=2, sort_keys=True) + "\n"


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("command", choices=("write", "check"))
    parser.add_argument("--localstack", type=Path, default=None, help="the LocalStack checkout")
    parser.add_argument("--out", type=Path, default=OUT)
    args = parser.parse_args()
    checkout = args.localstack or default_checkout()
    try:
        derived = text(derive(checkout))
    except DeriveError as error:
        raise SystemExit(f"localstack_operations: {error}") from error
    if args.command == "write":
        args.out.write_text(derived, encoding="utf-8")
        print(f"wrote {args.out}")
        return
    if args.out.read_text(encoding="utf-8") != derived:
        raise SystemExit(f"localstack_operations: {args.out} is not what {checkout} derives: run `make features-localstack`")
    print(f"{args.out} matches {checkout}")


if __name__ == "__main__":
    sys.exit(main())
