r"""Connect to Dagger sockets through the active session.

from dagger import socket

async with await socket.dial(service.endpoint("tcp-80").socket()) as stream:
    await stream.send(b"GET / HTTP/1.0\r\n\r\n")
    await stream.send_eof()
    async for chunk in stream:
        print(chunk)
"""

from __future__ import annotations

import asyncio
import base64
from contextlib import contextmanager
from typing import TYPE_CHECKING

import anyio
import grpc
from anyio.abc import ByteStream, Listener, SocketStream
from exceptiongroup import catch
from opentelemetry import propagate

from dagger.client._reverse import SocketListener
from dagger.client.gen import Socket, dag
from dagger.client.stream_pb2 import ConnectionData
from dagger.client.stream_pb2_grpc import SocketStub

if TYPE_CHECKING:
    from dagger.client.gen import Client

_CHUNK_SIZE = 64 * 1024


class SocketError(anyio.BrokenResourceError):
    """A connection failed or the engine aborted the stream."""

    def __init__(self, code: grpc.StatusCode, message: str):
        self.code = code
        super().__init__(message)


@contextmanager
def _rpc_errors():
    try:
        yield
    except grpc.aio.AioRpcError as exc:
        raise SocketError(exc.code(), exc.details()) from exc
    except asyncio.InvalidStateError as exc:
        # gRPC reports a write after remote shutdown as InvalidStateError.
        raise anyio.BrokenResourceError from exc


class _Connection(ByteStream):
    def __init__(self, call: grpc.aio.StreamStreamCall[ConnectionData, ConnectionData]):
        self._call = call
        self._buffer = b""
        self._eof = False
        self._sent_eof = False
        self._closed = False

    async def receive(self, max_bytes: int = _CHUNK_SIZE) -> bytes:
        if self._closed:
            raise anyio.ClosedResourceError
        if max_bytes < 1:
            msg = "max_bytes must be positive"
            raise ValueError(msg)
        while not self._buffer:
            if self._eof:
                raise anyio.EndOfStream
            with _rpc_errors():
                message = await self._call.read()
            if not isinstance(message, ConnectionData):
                self._eof = True
                raise anyio.EndOfStream
            self._buffer = message.data
            self._eof = message.close_write
        data, self._buffer = self._buffer[:max_bytes], self._buffer[max_bytes:]
        return data

    async def send(self, item: bytes) -> None:
        if self._closed or self._sent_eof:
            raise anyio.ClosedResourceError
        with _rpc_errors():
            for offset in range(0, len(item), _CHUNK_SIZE):
                data = item[offset : offset + _CHUNK_SIZE]
                await self._call.write(ConnectionData(data=data))

    async def send_eof(self) -> None:
        if self._closed:
            raise anyio.ClosedResourceError
        if not self._sent_eof:
            with _rpc_errors():
                await self._call.done_writing()
            self._sent_eof = True

    async def aclose(self) -> None:
        if self._closed:
            return
        self._closed = True
        try:
            # After a server half-close, allow the last write to reach the
            # engine before cancelling the call.
            if self._sent_eof and self._eof and not self._call.done():
                with _rpc_errors():
                    await self._call.read()
        finally:
            self._call.cancel()


class _Target:
    def __init__(self, sock: Socket, socket_id: str):
        session = sock._ctx.conn.session  # noqa: SLF001
        self._stub = SocketStub(session.grpc_channel)
        token = base64.b64encode(f"{session.conn.session_token}:".encode()).decode()
        self._headers = {
            "authorization": f"Basic {token}",
            "dagger-socket-id": socket_id,
        }

    async def dial(self) -> ByteStream:
        headers = self._headers.copy()
        propagate.inject(headers)
        call = self._stub.Connect(metadata=tuple(headers.items()))
        try:
            with _rpc_errors():
                metadata = await call.initial_metadata()
                if metadata.get("dagger-socket-connected") == "true":
                    return _Connection(call)
                # A rejected call carries its error in the trailing status.
                await call.read()
        except BaseException:
            call.cancel()
            raise
        call.cancel()
        msg = "Engine did not confirm the socket connection"
        raise SocketError(grpc.StatusCode.UNKNOWN, msg)


async def dial(sock: Socket) -> ByteStream:
    """Open a bidirectional byte stream to a Dagger socket.

    Use `send_eof()` to finish writing while continuing to read. Close the
    stream with `aclose()` or an async context manager.
    """
    return await _Target(sock, await sock.id()).dial()


async def _copy(source: ByteStream, target: ByteStream) -> None:
    async for data in source:
        await target.send(data)
    await target.send_eof()


async def forward(listener: Listener[SocketStream], sock: Socket) -> None:
    """Forward connections from an AnyIO listener to a Dagger socket.

    Closing the listener or cancelling this task stops forwarding and closes
    all active connections.
    """
    target = _Target(sock, await sock.id())

    async def relay(local: SocketStream) -> None:
        # An aborted connection must not stop the other clients.
        with catch(
            {
                (
                    anyio.BrokenResourceError,
                    anyio.ClosedResourceError,
                    OSError,
                ): lambda _: None
            }
        ):
            async with (
                local,
                await target.dial() as remote,
                anyio.create_task_group() as tg,
            ):
                tg.start_soon(_copy, local, remote)
                tg.start_soon(_copy, remote, local)

    with catch({anyio.ClosedResourceError: lambda _: None}):
        async with listener:
            await listener.serve(relay)


async def listen(sock: Socket | str, *, client: Client = dag) -> SocketListener:
    """Serve an existing native socket or socket ID.

    Use listener.socket for the materialized socket. Each accepted connection
    is an AnyIO byte stream. Closing the listener releases the registration.
    Requires asyncio and Unix socket support.

    Example::

        sock = dag.native_socket()
        async with await socket.listen(sock) as listener:
            async with anyio.create_task_group() as group:
                group.start_soon(listener.serve, handle_request)
                await use_socket(listener.socket)
                group.cancel_scope.cancel()
    """
    if isinstance(sock, str):
        ctx, socket_id = client._ctx, sock  # noqa: SLF001
    else:
        ctx, socket_id = sock._ctx, await sock.id()  # noqa: SLF001
    session = ctx.conn.session
    loaded = Socket(ctx.select_id("Socket", socket_id))
    with _rpc_errors():
        return await session.reverse_server.listen(session, socket_id, loaded)
