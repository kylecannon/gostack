"""Tests for parity/localstack_operations.py. Standard library only:

    python3 -m unittest discover -s parity -p 'test_*.py'

They hold the static reading of LocalStack's code on small sources; the
committed JSON is held to the pinned sources by test_features.py.
"""

from __future__ import annotations

import ast
import unittest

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

    def test_a_service_with_no_default_registration_is_refused(self) -> None:
        with self.assertRaisesRegex(lo.DeriveError, "no default registration for kms"):
            lo.registration(ast.parse(PROVIDERS), "kms")


class HandlersTest(unittest.TestCase):
    def test_the_api_maps_method_names_to_operations(self) -> None:
        self.assertEqual(lo.api_handlers(API, "sqs"), API_HANDLERS)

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
        handled = lo.provider_handlers(source, "SqsProvider", "SqsApi", API_HANDLERS, "provider.py")
        self.assertEqual(handled, {"CreateQueue", "ListQueues"})

    def test_a_method_that_only_raises_not_implemented_handles_nothing(self) -> None:
        source = '''
class SqsProvider(SqsApi):
    def create_queue(self, context, queue_name):
        """Not supported."""
        raise NotImplementedError

    def delete_queue(self, context, queue_url):
        raise NotImplementedError()

    def list_queues(self, context):
        if context:
            raise NotImplementedError
        return {}
'''
        handled = lo.provider_handlers(source, "SqsProvider", "SqsApi", API_HANDLERS, "provider.py")
        self.assertEqual(handled, {"ListQueues"})

    def test_a_provider_with_another_base_is_refused(self) -> None:
        source = "class SqsProvider(SqsApi, Mixin):\n    pass\n"
        with self.assertRaisesRegex(lo.DeriveError, "bases"):
            lo.provider_handlers(source, "SqsProvider", "SqsApi", API_HANDLERS, "provider.py")


class MotoTest(unittest.TestCase):
    COVERAGE = "## sqs\n<details>\n\n- [X] create_queue\n- [ ] delete_queue\n- [X] list_queues\n</details>\n\n## ssm\n- [X] x\n"

    def test_ticked_rows_are_named_by_the_api(self) -> None:
        sections = lo.moto_sections(self.COVERAGE)
        self.assertEqual(lo.moto_ticked(sections["sqs"], API_HANDLERS, "sqs"), {"CreateQueue", "ListQueues"})
        self.assertEqual(sections["ssm"], {"x": True})

    def test_a_row_naming_no_operation_of_the_api_is_refused(self) -> None:
        with self.assertRaisesRegex(lo.DeriveError, "purge_queue"):
            lo.moto_ticked({"purge_queue": True}, API_HANDLERS, "sqs")


if __name__ == "__main__":
    unittest.main()
