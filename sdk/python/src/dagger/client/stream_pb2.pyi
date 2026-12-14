from google.protobuf import descriptor as _descriptor
from google.protobuf import message as _message
from typing import ClassVar as _ClassVar, Optional as _Optional

DESCRIPTOR: _descriptor.FileDescriptor

class ListenRequest(_message.Message):
    __slots__ = ("listener_id", "server_id")
    LISTENER_ID_FIELD_NUMBER: _ClassVar[int]
    SERVER_ID_FIELD_NUMBER: _ClassVar[int]
    listener_id: str
    server_id: str
    def __init__(self, listener_id: _Optional[str] = ..., server_id: _Optional[str] = ...) -> None: ...

class Listening(_message.Message):
    __slots__ = ()
    def __init__(self) -> None: ...

class ConnectionData(_message.Message):
    __slots__ = ("data", "close_write")
    DATA_FIELD_NUMBER: _ClassVar[int]
    CLOSE_WRITE_FIELD_NUMBER: _ClassVar[int]
    data: bytes
    close_write: bool
    def __init__(self, data: _Optional[bytes] = ..., close_write: bool = ...) -> None: ...
