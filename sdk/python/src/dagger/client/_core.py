import collections
import dataclasses
import enum
import functools
import logging
import typing
from collections.abc import Callable
from dataclasses import MISSING
from typing import (
    Any,
    TypeVar,
    overload,
)

import anyio
import cattrs
import exceptiongroup
import gql
import graphql
import httpx
from beartype.door import TypeHint
from cattrs.gen import make_dict_unstructure_fn, override
from cattrs.preconf.json import make_converter as make_json_converter
from gql.dsl import (
    DSLField,
    DSLInlineFragment,
    DSLQuery,
    DSLSchema,
    DSLSelectable,
    DSLType,
    dsl_gql,
)
from gql.transport.exceptions import (
    TransportClosed,
    TransportConnectionFailed,
    TransportProtocolError,
    TransportQueryError,
    TransportServerError,
)
from typing_extensions import TypeForm

from dagger import (
    DaggerError,
    InvalidQueryError,
    TransportError,
)
from dagger._exceptions import _query_error_from_transport
from dagger.client._session import BaseConnection, SharedConnection
from dagger.client.base import Input, Scalar, Type

from ._guards import IDType, is_id_type

logger = logging.getLogger(__name__)

T = TypeVar("T")
Obj_T = TypeVar("Obj_T", bound=Type)


class Arg(typing.NamedTuple):
    name: str  # GraphQL name
    value: Any
    default: Any = MISSING


@dataclasses.dataclass(slots=True)
class Field:
    type_name: str
    name: str
    args: dict[str, Any]
    children: dict[str, "Field"] = dataclasses.field(default_factory=dict)
    # When set, children are wrapped in an inline fragment on this type:
    # field(args) { ... on inline_type { children } }
    inline_type: str | None = None

    def to_dsl(self, schema: DSLSchema) -> DSLField:
        type_: DSLType = getattr(schema, self.type_name)
        field_ = getattr(type_, self.name)(**self.args)
        if self.children:
            child_fields = {
                name: child.to_dsl(schema) for name, child in self.children.items()
            }
            if self.inline_type is not None:
                frag_type: DSLType = getattr(schema, self.inline_type)
                inline = DSLInlineFragment().on(frag_type).select(**child_fields)
                field_ = field_.select(inline)
            else:
                field_ = field_.select(**child_fields)
        return field_

    def add_child(self, child: "Field") -> "Field":
        return dataclasses.replace(self, children={child.name: child})


@dataclasses.dataclass(slots=True)
class Context:
    conn: BaseConnection = dataclasses.field(
        default_factory=SharedConnection,
        compare=False,
    )
    selections: collections.deque[Field] = dataclasses.field(
        default_factory=collections.deque
    )
    converter: cattrs.Converter = dataclasses.field(
        init=False,
        compare=False,
    )

    def __post_init__(self):
        self.converter = make_converter(self)

    def select(
        self,
        type_name: str,
        field_name: str,
        args: typing.Sequence[Arg],
    ) -> "Context":
        args_ = self.converter.unstructure(
            {arg.name: arg.value for arg in args if arg.value != arg.default}
        )
        field_ = Field(type_name, field_name, args_)
        selections = self.selections.copy()
        selections.append(field_)
        selected = dataclasses.replace(self, selections=selections)
        if type_name == "Query" and field_name == "socketListener":
            # All child queries share one lazy ID, including queries built
            # before the listener starts serving.
            return self.select_id("SocketListener", _ListenerID(selected))
        return selected

    def select_multiple(self, type_name: str, **fields: str) -> "Context":
        selections = self.selections.copy()
        parent = selections.pop()
        # When selecting multiple fields, set them as children of the last
        # selection to make `build` logic simpler.
        field_ = dataclasses.replace(
            parent,
            # Using kwargs for alias names. This way the returned result
            # is already formatted with the python name we expect.
            children={k: Field(type_name, v, {}) for k, v in fields.items()},
        )
        selections.append(field_)
        return dataclasses.replace(self, selections=selections)

    def root_select(
        self,
        field_name: str,
        args: typing.Sequence[Arg],
    ) -> "Context":
        ctx = dataclasses.replace(self, selections=collections.deque())
        return ctx.select("Query", field_name, args)

    def select_id(self, type_name: str, id_value: "str | _ListenerID") -> "Context":
        """Load an object by its ID via node(id:) with an inline fragment."""
        ctx = dataclasses.replace(self, selections=collections.deque())
        node_field = Field(
            type_name="Query",
            name="node",
            args={"id": id_value},
            inline_type=type_name,
        )
        selections = ctx.selections.copy()
        selections.append(node_field)
        return dataclasses.replace(ctx, selections=selections)

    async def build(self) -> DSLSelectable:
        if not self.selections:
            msg = "No field has been selected"
            raise InvalidQueryError(msg)

        def _collapse(child: Field, field_: Field):
            return field_.add_child(child)

        # This transforms the selection set into a single root Field, where
        # the `children` attribute is set to the next selection in the set,
        # and so on...
        root = functools.reduce(_collapse, reversed(self.selections))

        # `to_dsl` will cascade to all children, until the end.
        try:
            return root.to_dsl(DSLSchema(await self.conn.session.get_schema()))
        except (graphql.GraphQLError, AttributeError, TypeError) as e:
            logger.exception("GraphQL query builder failed to build query")
            msg = (
                "Failed to build GraphQL query, probably due to a schema validation "
                "issue. Please file a bug report because anything that could "
                "fail to validate at this point should really happen sooner. "
                "See Python logs for more details."
            )
            raise InvalidQueryError(msg) from e

    async def request(self) -> gql.GraphQLRequest:
        return dsl_gql(DSLQuery(await self.build()))

    @overload
    async def execute(self, return_type: None = None) -> None: ...

    @overload
    async def execute(self, return_type: TypeForm[T] | type[T]) -> T: ...

    async def execute(
        self, return_type: TypeForm[T] | type[T] | None = None
    ) -> T | None:
        await self.resolve_ids()
        request = await self.request()

        try:
            result = await self.conn.session.execute(request)

        except TransportClosed as e:
            msg = (
                "Connection to engine has been closed. Make sure you're "
                "calling the API within a `dagger.connection()` context."
            )
            raise TransportError(msg) from e

        except (TransportProtocolError, TransportServerError) as e:
            msg = f"Unexpected response from engine: {e}"
            raise TransportError(msg) from e

        except TransportConnectionFailed as e:
            if not (msg := str(e)):
                match e.__cause__:
                    case httpx.TimeoutException():
                        msg = (
                            "Request timed out. Try setting a higher timeout value "
                            "for this connection."
                        )
                    case _:
                        msg = "Failed to execute request"

            raise TransportError(msg) from e

        except TransportQueryError as e:
            if error := _query_error_from_transport(e, request):
                raise error from e
            raise

        return self.get_value(result, return_type) if return_type else None

    async def execute_object_list(
        self,
        element_type: type[Obj_T],
    ) -> list[Obj_T]:
        @dataclasses.dataclass
        class Response:
            id: str

        ctx = element_type(self)._select("id", [])  # noqa: SLF001
        ids = await ctx.execute(list[Response])

        gql_name = element_type._graphql_name()  # noqa: SLF001
        return [element_type(ctx.select_id(gql_name, v.id)) for v in ids]

    async def execute_object(self, object_type: type[Obj_T]) -> Obj_T | None:
        ctx = self.select("id", [])
        id_ = await ctx.execute(str | None)
        if id_ is None:
            return None

        gql_name = object_type._graphql_name()  # noqa: SLF001
        return object_type(ctx.select_id(gql_name, id_))

    @overload
    async def execute_sync(
        self,
        obj: Obj_T,
        field_name: str = ...,
        args: typing.Sequence[Arg] = ...,
    ) -> Obj_T: ...

    @overload
    async def execute_sync(
        self,
        obj: Type,
        field_name: str,
        args: typing.Sequence[Arg],
        object_type: type[Obj_T],
    ) -> Obj_T: ...

    async def execute_sync(
        self,
        obj: Type,
        field_name: str = "sync",
        args: typing.Sequence[Arg] = (),
        object_type: type[Type] | None = None,
    ) -> Type:
        """Execute an ID-returning field and load the object it identifies.

        Sync-like fields reload ``obj``'s own type; ``object_type`` names the
        type for a field whose expected type is another object.
        """
        ctx = obj._select(field_name, args)  # noqa: SLF001
        id_ = await ctx.execute(Scalar)
        cls = object_type or obj.__class__
        ctx = self.select_id(cls._graphql_name(), id_)
        return cls(ctx)

    @overload
    def get_value(self, value: None, return_type: Any) -> None: ...

    @overload
    def get_value(self, value: dict[str, Any], return_type: type[T]) -> T: ...

    def get_value(self, value: dict[str, Any] | None, return_type: type[T]) -> T | None:
        type_hint = TypeHint(return_type)

        for f in self.selections:
            if not isinstance(value, dict):
                break
            value = value[f.name]

        if value is None and not type_hint.is_bearable(value):
            msg = (
                "Required field got a null response. Check if parent fields are valid."
            )
            raise InvalidQueryError(msg)

        return self.converter.structure(value, return_type)

    def handle_group_err(self, grp: exceptiongroup.BaseExceptionGroup):
        """Handle exception group errors."""
        # just re-raise the first one
        for exc in grp.exceptions:
            raise exc from None

    async def resolve_ids(self) -> None:
        """Replace Type object instances with their ID implicitly."""

        # Mutate the unstructured arguments to avoid re-fetching on forked pipelines.
        async def _resolve_id(values: Any, key: str | int, value: IDType):
            values[key] = await value.id()

        def _walk(values: Any):
            items = values.items() if isinstance(values, dict) else enumerate(values)
            for key, value in items:
                if is_id_type(value):
                    tg.start_soon(_resolve_id, values, key, value)
                elif isinstance(value, dict):
                    _walk(value)
                elif isinstance(value, typing.Sequence) and not isinstance(
                    value, (str, bytes, bytearray)
                ):
                    # Normalize immutable sequences, but keep existing lists:
                    # concurrent forks may already be resolving into them.
                    if not isinstance(value, list):
                        values[key] = list(value)
                    _walk(values[key])

        # Resolve all IDs concurrently, including those nested in input objects.
        with exceptiongroup.catch(
            {(graphql.GraphQLError, DaggerError): self.handle_group_err}
        ):
            async with anyio.create_task_group() as tg:
                for sel in self.selections:
                    _walk(sel.args)


class _ListenerID(Type):
    """Resolve one listener even if multiple queries run concurrently."""

    def __init__(self, ctx: Context):
        super().__init__(ctx)
        self._lock = anyio.Lock()
        self._id: str | None = None

    async def id(self) -> str:
        async with self._lock:
            if self._id is None:
                query = self._ctx.select("SocketListener", "id", [])
                self._id = await query.execute(str)
            return self._id


def make_converter(ctx: Context):
    conv = make_json_converter(
        omit_if_default=True,
        detailed_validation=False,
    )

    # For types that were returned from a list we need to set
    # their private attributes with a custom structuring function.

    def _needs_hook(cls: type) -> bool:
        return issubclass(cls, Type) and hasattr(cls, "__slots__")

    def _struct(d: dict[str, Any], cls: type) -> Any:
        obj = cls(ctx)
        hints = typing.get_type_hints(cls)
        for slot in getattr(cls, "__slots__", ()):
            t = hints.get(slot)
            if t and slot in d:
                setattr(obj, slot, conv.structure(d[slot], t))
        return obj

    conv.register_structure_hook_func(
        _needs_hook,
        _struct,
    )

    # Input objects are dataclasses with snake_case attributes; send them
    # by their GraphQL field names instead (e.g. `call_id` as `callId`).
    def _is_input(cls: Any) -> bool:
        try:
            return issubclass(cls, Input)
        except TypeError:  # not a class, e.g. a generic alias
            return False

    def _unstructure_input_fn(cls: type[Input]) -> Callable[[Input], dict[str, Any]]:
        return make_dict_unstructure_fn(
            cls,
            conv,
            _cattrs_omit_if_default=conv.omit_if_default,
            **{
                name: override(rename=graphql_name)
                for name, graphql_name in cls._graphql_field_names().items()
            },
        )

    conv.register_unstructure_hook_factory(_is_input, _unstructure_input_fn)

    configure_converter_enum(conv)

    return conv


def configure_converter_enum(conv: cattrs.Converter, cl: typing.Any = enum.Enum):
    """Register hooks for structuring and destructuring enums using member names."""

    def to_enum_name(val: enum.Enum) -> str:
        return val.name

    def from_enum_name(name: str, cls: type[enum.Enum]) -> enum.Enum:
        return cls[name]

    conv.register_unstructure_hook(cl, to_enum_name)
    conv.register_structure_hook(cl, from_enum_name)
