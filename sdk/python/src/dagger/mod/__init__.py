from typing_extensions import Doc

from dagger.mod._arguments import Batch
from dagger.mod._arguments import DefaultAddress
from dagger.mod._arguments import DefaultPath
from dagger.mod._arguments import Deprecated
from dagger.mod._arguments import Ignore
from dagger.mod._arguments import Name
from dagger.mod._module import Module
from dagger.mod._types import Enum


_default_mod = Module()

agent = _default_mod.agent
check = _default_mod.check
collection = _default_mod.collection
delta = _default_mod.delta
get = _default_mod.get
keys = _default_mod.keys
enum_type = _default_mod.enum_type
function = _default_mod.function
field = _default_mod.field
generate = _default_mod.generate
interface = _default_mod.interface
object_type = _default_mod.object_type
up = _default_mod.up


def default_module() -> Module:
    """Return the default Module builder instance."""
    return _default_mod


__all__ = [
    "Batch",
    "DefaultAddress",
    "DefaultPath",
    "Deprecated",
    "Doc",  # Only re-exported because it's in `typing_extensions`.
    "Enum",
    "Ignore",
    "Name",
    "agent",
    "check",
    "collection",
    "delta",
    "enum_type",
    "field",
    "function",
    "generate",
    "get",
    "interface",
    "keys",
    "object_type",
    "up",
]
