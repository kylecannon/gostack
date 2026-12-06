"""Tests for parity/localstack_operations.py. Standard library only:

    python3 -m unittest discover -s parity -p 'test_*.py'

They hold the static reading of LocalStack's code on small sources, and the
committed parity/features-localstack.json to the pinned sources when the
LocalStack checkout is present (`make features-localstack-check` in parity.yml
holds it without one being skipped).
"""

from __future__ import annotations

import ast
import json
import subprocess
import unittest
from unittest import mock

import localstack_operations as lo

PROVIDERS = '''
from localstack.services.plugins import aws_provider

@aws_provider()
def sqs():
    from localstack.services.sqs.provider import SqsProvider

    provider = SqsProvider()
    return Service.for_provider(provider)


@aws_provider(api="sqs", name="v2")
def sqs_v2():
    from localstack.services.sqs.v2.provider import OtherProvider

    provider = OtherProvider()
    return Service.for_provider(provider)


@aws_provider()
def ssm():
    from localstack.services.moto import MotoFallbackDispatcher
    from localstack.services.ssm.provider import SsmProvider

    provider = SsmProvider()
    return Service.for_provider(provider, dispatch_table_factory=MotoFallbackDispatcher)


@aws_provider()
def dynamodb():
    from localstack.services.dynamodb.provider import DynamoDBProvider

    provider = DynamoDBProvider()
    return Service.for_provider(provider, dispatch_table_factory=lambda p: HttpFallbackDispatcher(p, p.url))


@aws_provider()
def kms():
    from localstack.services.kms.provider import KmsProvider

    provider = KmsProvider()
    return Service.for_provider(provider, dispatch_table_factory=OtherDispatcher)


@aws_provider()
def sns():
    from localstack.services.sns.provider import SnsProvider

    provider = SnsProvider()
    return provider
'''

API = '''
class SqsApi:
    service = "sqs"

    @handler("CreateQueue")
    def create_queue(self, context, queue_name):
        raise NotImplementedError

    @handler("DeleteQueue")
    def delete_queue(self, context, queue_url):
        raise NotImplementedError

    @handler("ListQueues")
    def list_queues(self, context):
        raise NotImplementedError
'''

API_HANDLERS = {"create_queue": "CreateQueue", "delete_queue": "DeleteQueue", "list_queues": "ListQueues"}


class RegistrationTest(unittest.TestCase):
    def test_the_default_registration_names_the_provider_and_no_fallback(self) -> None:
        self.assertEqual(
            lo.registration(ast.parse(PROVIDERS), "sqs"), ("localstack.services.sqs.provider", "SqsProvider", lo.NONE)
        )

    def test_moto_fallback_is_read_from_the_dispatch_table_factory(self) -> None:
        self.assertEqual(lo.registration(ast.parse(PROVIDERS), "ssm")[2], lo.MOTO)

    def test_a_forwarding_fallback_is_neither_moto_nor_none(self) -> None:
        self.assertEqual(lo.registration(ast.parse(PROVIDERS), "dynamodb")[2], lo.FORWARDED)

    def test_an_unknown_dispatch_table_factory_is_refused(self) -> None:
        with self.assertRaisesRegex(lo.DeriveError, "unknown dispatch_table_factory OtherDispatcher"):
            lo.registration(ast.parse(PROVIDERS), "kms")

    def test_a_registration_with_no_for_provider_is_refused(self) -> None:
        with self.assertRaisesRegex(lo.DeriveError, "0 Service.for_provider calls"):
            lo.registration(ast.parse(PROVIDERS), "sns")

    def test_a_service_with_no_default_registration_is_refused(self) -> None:
        with self.assertRaisesRegex(lo.DeriveError, "no default registration for sts"):
            lo.registration(ast.parse(PROVIDERS), "sts")


def methods(body: str) -> dict[str, str]:
    return lo.provider_methods(f"class SqsProvider(SqsApi):\n{body}", "SqsProvider", "SqsApi", API_HANDLERS, "provider.py")


class HandlersTest(unittest.TestCase):
    def test_the_api_maps_method_names_to_operations(self) -> None:
        self.assertEqual(lo.api_class(API, "sqs"), ("SqsApi", API_HANDLERS))

    def test_an_override_and_an_explicit_handler_both_count_and_helpers_do_not(self) -> None:
        source = '''
class SqsProvider(SqsApi, ServiceLifecycleHook):
    def create_queue(self, context, queue_name):
        return {}

    @handler("ListQueues", expand=False)
    def my_list(self, context, request):
        return {}

    def _helper(self):
        pass
'''
        found = lo.provider_methods(source, "SqsProvider", "SqsApi", API_HANDLERS, "provider.py")
        self.assertEqual(found, {"CreateQueue": "handled", "ListQueues": "handled"})

    def test_a_method_that_only_raises_not_implemented_is_a_stub(self) -> None:
        found = methods('''
    def create_queue(self, context, queue_name):
        """Not supported."""
        raise NotImplementedError

    def delete_queue(self, context, queue_url):
        raise NotImplementedError()

    def list_queues(self, context):
        if context:
            raise NotImplementedError
        return {}
''')
        self.assertEqual(found, {"CreateQueue": "stub", "DeleteQueue": "stub", "ListQueues": "handled"})

    def test_a_method_that_logs_then_raises_is_a_stub(self) -> None:
        found = methods('''
    def create_queue(self, context, queue_name):
        LOG.warning("not supported: %s", queue_name)
        LOG.debug("really")
        raise NotImplementedError("CreateQueue")

    def delete_queue(self, context, queue_url):
        LOG.warning("not supported")
        do_something()
        raise NotImplementedError
''')
        self.assertEqual(found, {"CreateQueue": "stub", "DeleteQueue": "handled"})

    def test_not_implemented_avoid_fallback_is_a_stub_that_keeps_the_fallback_out(self) -> None:
        found = methods('''
    def create_queue(self, context, queue_name):
        raise NotImplementedAvoidFallbackError

    def delete_queue(self, context, queue_url):
        LOG.info("no")
        raise NotImplementedAvoidFallbackError("no fallback")
''')
        self.assertEqual(found, {"CreateQueue": "avoid", "DeleteQueue": "avoid"})

    def test_a_method_that_only_returns_motos_answer_passes_to_moto(self) -> None:
        found = methods('''
    @handler("CreateQueue", expand=False)
    def create_queue(self, context, request):
        """Checks, then moto."""
        self._raise_if_invalid(request["QueueName"])
        if not request.get("Attributes"):
            raise InvalidParameterValue("no")
        return call_moto(context, request)

    def delete_queue(self, context, queue_url):
        return DeleteQueueResult(**call_moto(context))

    def list_queues(self, context):
        return call_moto_with_request(context, {"MaxResults": 1})
''')
        self.assertEqual(found, {"CreateQueue": "moto", "DeleteQueue": "moto", "ListQueues": "moto"})

    def test_a_method_that_answers_itself_on_some_path_does_not_pass_to_moto(self) -> None:
        found = methods('''
    def create_queue(self, context, queue_name):
        if queue_name == "local":
            return {"QueueUrl": "x"}
        return call_moto(context)

    def delete_queue(self, context, queue_url):
        response = call_moto(context)
        response["x"] = 1
        return response

    def list_queues(self, context):
        return ListQueuesResult(QueueUrls=call_moto(context)["QueueUrls"])
''')
        self.assertEqual(found, {"CreateQueue": "handled", "DeleteQueue": "handled", "ListQueues": "handled"})

    def test_a_provider_with_another_base_is_refused(self) -> None:
        source = "class SqsProvider(SqsApi, Mixin):\n    pass\n"
        with self.assertRaisesRegex(lo.DeriveError, "bases"):
            lo.provider_methods(source, "SqsProvider", "SqsApi", API_HANDLERS, "provider.py")


class MotoTest(unittest.TestCase):
    COVERAGE = (
        "## sqs\n<details>\n<summary>66% implemented</summary>\n\n- [X] create_queue\n- [ ] delete_queue\n"
        "- [X] list_queues\n</details>\n\n## ssm\n- [X] x\n\n## Unimplemented:\n- other\n"
    )

    def test_ticked_rows_are_named_by_the_api(self) -> None:
        section = lo.moto_section(self.COVERAGE, "sqs")
        self.assertEqual(section, {"create_queue": True, "delete_queue": False, "list_queues": True})
        self.assertEqual(lo.moto_ticked(section, API_HANDLERS, "sqs"), {"CreateQueue", "ListQueues"})
        self.assertEqual(lo.moto_section(self.COVERAGE, "ssm"), {"x": True})

    def test_a_row_naming_no_operation_of_the_api_is_refused(self) -> None:
        with self.assertRaisesRegex(lo.DeriveError, "purge_queue"):
            lo.moto_ticked({"purge_queue": True}, API_HANDLERS, "sqs")

    def test_a_line_that_is_not_a_row_is_refused(self) -> None:
        for line in ("- [x] purge_queue", "- [X] purge_queue (partial)", "* [X] purge_queue", "note"):
            with self.assertRaisesRegex(lo.DeriveError, "not a row"):
                lo.moto_section(f"## sqs\n<details>\n- [X] create_queue\n{line}\n</details>\n", "sqs")

    def test_a_section_with_no_rows_is_refused(self) -> None:
        with self.assertRaisesRegex(lo.DeriveError, "sqs: no rows"):
            lo.moto_section("## sqs\n<details>\n<summary>0% implemented</summary>\n\n</details>\n## ssm\n- [X] x\n", "sqs")

    def test_a_missing_or_repeated_section_is_refused(self) -> None:
        with self.assertRaisesRegex(lo.DeriveError, "0 sections sns"):
            lo.moto_section(self.COVERAGE, "sns")
        with self.assertRaisesRegex(lo.DeriveError, "2 sections sqs"):
            lo.moto_section(self.COVERAGE + "## sqs\n- [X] create_queue\n", "sqs")


# A LocalStack tree for derive_from: sqs with no fallback, ssm with the moto
# fallback, dynamodb forwarded, each with the operations of the API above.
def api_source(name: str) -> str:
    return API.replace("SqsApi", f"{name}Api").replace('"sqs"', f'"{name.lower()}"')


TREE_PROVIDERS = '''
@aws_provider()
def sqs():
    from localstack.services.sqs.provider import SqsProvider
    provider = SqsProvider()
    return Service.for_provider(provider)


@aws_provider()
def ssm():
    from localstack.services.ssm.provider import SsmProvider
    provider = SsmProvider()
    return Service.for_provider(provider, dispatch_table_factory=MotoFallbackDispatcher)


@aws_provider()
def dynamodb():
    from localstack.services.dynamodb.provider import DynamoDBProvider
    provider = DynamoDBProvider()
    return Service.for_provider(provider, dispatch_table_factory=lambda p: HttpFallbackDispatcher(p, p.url))
'''

TREE = {
    "services/providers.py": TREE_PROVIDERS,
    "aws/api/sqs/__init__.py": api_source("Sqs"),
    "aws/api/ssm/__init__.py": api_source("Ssm"),
    "aws/api/dynamodb/__init__.py": api_source("DynamoDB"),
    "services/sqs/provider.py": '''
class SqsProvider(SqsApi):
    def create_queue(self, context, queue_name):
        return call_moto(context)

    def delete_queue(self, context, queue_url):
        raise NotImplementedError
''',
    "services/ssm/provider.py": '''
class SsmProvider(SsmApi):
    def create_queue(self, context, queue_name):
        check(queue_name)
        return call_moto(context)

    def delete_queue(self, context, queue_url):
        raise NotImplementedAvoidFallbackError
''',
    "services/dynamodb/provider.py": '''
class DynamoDBProvider(DynamoDBApi):
    def create_queue(self, context, queue_name):
        return {}

    def delete_queue(self, context, queue_url):
        raise NotImplementedAvoidFallbackError
''',
}

TREE_COVERAGE = (
    "## dynamodb\n- [X] create_queue\n- [X] delete_queue\n- [X] list_queues\n\n"
    "## sqs\n- [X] create_queue\n- [X] delete_queue\n- [X] list_queues\n\n"
    "## ssm\n- [ ] create_queue\n- [X] delete_queue\n- [X] list_queues\n"
)


def derive(tree: dict[str, str] = TREE, coverage: str = TREE_COVERAGE, services=("dynamodb", "sqs", "ssm")) -> dict:
    return lo.derive_from(tree.__getitem__, coverage, services)


class DeriveFromTest(unittest.TestCase):
    def test_a_service_with_no_fallback_counts_only_its_provider(self) -> None:
        # Its provider passes CreateQueue to moto, so moto's section is read.
        sqs = derive()["sqs"]
        self.assertEqual(sqs["fallback"], lo.NONE)
        self.assertEqual(sqs["handled"], ["CreateQueue"])
        self.assertEqual(sqs["moto"], [], "moto ticks DeleteQueue and ListQueues, but nothing falls back to it")
        self.assertEqual(sqs["moto_lacks"], [])
        self.assertEqual(sqs["forwarded"], [])

    def test_the_moto_fallback_counts_what_moto_ticks_and_the_provider_leaves(self) -> None:
        ssm = derive()["ssm"]
        self.assertEqual(ssm["fallback"], lo.MOTO)
        self.assertEqual(ssm["handled"], [])
        self.assertEqual(ssm["moto"], ["ListQueues"], "DeleteQueue avoids the fallback, though moto ticks it")
        self.assertEqual(ssm["moto_lacks"], ["CreateQueue"])

    def test_a_pass_to_moto_counts_when_moto_ticks_the_operation(self) -> None:
        coverage = TREE_COVERAGE.replace("- [ ] create_queue", "- [X] create_queue")
        self.assertEqual(derive(coverage=coverage)["ssm"]["handled"], ["CreateQueue"])
        self.assertEqual(derive(coverage=coverage)["ssm"]["moto_lacks"], [])

    def test_a_forwarding_fallback_lists_what_it_forwards(self) -> None:
        dynamodb = derive()["dynamodb"]
        self.assertEqual(dynamodb["fallback"], lo.FORWARDED)
        self.assertEqual(dynamodb["handled"], ["CreateQueue"])
        self.assertEqual(dynamodb["moto"], [])
        self.assertEqual(dynamodb["forwarded"], ["ListQueues"], "DeleteQueue avoids the fallback")

    def test_a_pass_to_moto_in_a_service_moto_has_no_section_for_is_refused(self) -> None:
        tree = {**TREE, "services/sqs/provider.py": "class SqsProvider(SqsApi):\n    def create_queue(self, c, q):\n        return call_moto(c)\n"}
        coverage = TREE_COVERAGE.replace("## sqs\n- [X] create_queue\n- [X] delete_queue\n- [X] list_queues\n\n", "")
        with self.assertRaisesRegex(lo.DeriveError, "0 sections sqs"):
            derive(tree, coverage)

    def test_a_service_named_by_a_python_keyword_reads_its_api_from_the_underscored_package(self) -> None:
        # LocalStack's api package for lambda is aws/api/lambda_; aws/api/lambda is absent.
        tree = {
            **TREE,
            "services/providers.py": TREE_PROVIDERS + '''

@aws_provider(api="lambda")
def lambda_():
    from localstack.services.lambda_.provider import LambdaProvider
    provider = LambdaProvider()
    return Service.for_provider(provider)
''',
            "aws/api/lambda_/__init__.py": api_source("Lambda"),
            "services/lambda_/provider.py": "class LambdaProvider(LambdaApi):\n    def create_queue(self, c, q):\n        return {}\n",
        }
        entry = derive(tree, services=("lambda",))["lambda"]
        self.assertEqual(entry["provider"], "localstack.services.lambda_.provider.LambdaProvider")
        self.assertEqual(entry["handled"], ["CreateQueue"])

    def test_the_operation_lists_are_disjoint_subsets_of_the_api(self) -> None:
        for service, entry in derive().items():
            lists = [set(entry[name]) for name in ("handled", "moto", "moto_lacks", "forwarded")]
            self.assertLessEqual(set().union(*lists), set(entry["operations"]), service)
            self.assertEqual(sum(map(len, lists)), len(set().union(*lists)), service)


class DeriveTest(unittest.TestCase):
    """derive()'s refusals, which come before any read of the checkout."""

    def records(self, **change: str) -> dict[str, str]:
        return {**lo.lock_records(), **change}

    def derive_with(self, records: dict[str, str]) -> None:
        with mock.patch.object(lo, "lock_records", return_value=records):
            lo.derive(lo.ROOT / "no-such-checkout")

    def test_a_lock_with_no_full_localstack_sha_is_refused(self) -> None:
        for sha in ("", "8b9a79f", "g" * 40):
            with self.assertRaisesRegex(lo.DeriveError, "no full localstack_sha"):
                self.derive_with(self.records(localstack_sha=sha))

    def test_a_moto_coverage_file_that_does_not_match_its_lock_hash_is_refused(self) -> None:
        with self.assertRaisesRegex(lo.DeriveError, "does not match its SOURCES.lock hash"):
            self.derive_with(self.records(moto_coverage_sha256="0" * 64))


class CommittedFileTest(unittest.TestCase):
    """The committed parity/features-localstack.json is what the pinned
    LocalStack checkout derives. Skipped without that checkout; parity.yml runs
    `make features-localstack-check`, which is not."""

    def test_the_committed_file_is_what_the_pinned_sources_derive(self) -> None:
        checkout = lo.default_checkout()
        sha = lo.lock_records().get("localstack_sha", "")
        if not checkout.is_dir():
            self.skipTest(f"no LocalStack checkout at {checkout}")
        found = subprocess.run(["git", "-C", str(checkout), "cat-file", "-e", f"{sha}^{{commit}}"], capture_output=True, check=False)
        if found.returncode != 0:
            self.skipTest(f"the LocalStack checkout at {checkout} lacks the pinned commit {sha}")
        self.assertEqual(json.loads(lo.OUT.read_text(encoding="utf-8")), lo.derive(checkout))


if __name__ == "__main__":
    unittest.main()
