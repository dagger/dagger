"""Serve gRPC on one connection opened to the session by the SDK."""

from __future__ import annotations

import asyncio
import base64
import contextlib
import tempfile
from pathlib import Path
from typing import TYPE_CHECKING

import anyio
import grpc
from anyio.abc import ByteStream, Listener

from dagger.client.git_auth_pb2 import GitCredential
from dagger.client.git_auth_pb2_grpc import add_GitHTTPAuthServicer_to_server
from dagger.client.registry_auth_pb2 import RegistryCredential
from dagger.client.registry_auth_pb2_grpc import (
    add_ContainerRegistryAuthServicer_to_server,
)
from dagger.client.stream_pb2 import ConnectionData, ListenRequest
from dagger.client.stream_pb2_grpc import (
    SocketListenerStub,
    SocketServicer,
    add_SocketServicer_to_server,
)

if TYPE_CHECKING:
    from anyio.abc import TaskGroup

    from dagger.client._session import ClientSession, ConnectParams


class _Accepted(ByteStream):
    def __init__(self, context):
        self.context = context
        self.done = anyio.Event()
        self.buffer = b""
        self.eof = False
        self.sent_eof = False

    async def receive(self, max_bytes: int = 65536) -> bytes:
        if max_bytes < 1:
            msg = "max_bytes must be positive"
            raise ValueError(msg)
        while not self.buffer:
            if self.eof:
                raise anyio.EndOfStream
            if self.done.is_set():
                raise anyio.ClosedResourceError
            item = await self.context.read()
            if item is grpc.aio.EOF:
                self.eof = True
                raise anyio.EndOfStream
            self.buffer = item.data
        data, self.buffer = self.buffer[:max_bytes], self.buffer[max_bytes:]
        return data

    async def send(self, item: bytes) -> None:
        if self.done.is_set() or self.sent_eof:
            raise anyio.ClosedResourceError
        for i in range(0, len(item), 65536):
            await self.context.write(ConnectionData(data=item[i : i + 65536]))

    async def send_eof(self) -> None:
        if not self.sent_eof:
            await self.context.write(ConnectionData(close_write=True))
            self.sent_eof = True

    async def aclose(self) -> None:
        self.done.set()


class SocketServer(Listener[ByteStream]):
    """A listener for connections to a Dagger socket."""

    def __init__(
        self, server: ReverseServer, key: str, registration, kind: str, lookup
    ):
        self.kind = kind
        self.lookup = lookup
        self.server = server
        self.key = key
        self.registration = registration
        self.send, self.receive = anyio.create_memory_object_stream[_Accepted]()
        server.listeners[self.key] = self

    async def accept(self) -> ByteStream:
        """Wait for the next connection."""
        return await self.receive.receive()

    async def serve(self, handler, task_group: TaskGroup | None = None) -> None:
        async with anyio.create_task_group() as group:
            async for stream in self.receive:
                (task_group or group).start_soon(handler, stream)

    async def aclose(self) -> None:
        if self.server.listeners.get(self.key) is not self:
            return
        del self.server.listeners[self.key]
        self.send.close()
        self.receive.close()
        if not self.registration.done():
            try:
                await self.registration.done_writing()
                await self.registration.read()
            finally:
                self.registration.cancel()


async def _copy(reader: asyncio.StreamReader, writer: asyncio.StreamWriter) -> None:
    try:
        while data := await reader.read(65536):
            writer.write(data)
            await writer.drain()
    except ConnectionError:
        pass
    finally:
        writer.close()


class ReverseServer(SocketServicer):
    """All listeners for one client share a single gRPC server."""

    def __init__(self, params: ConnectParams):
        self.params = params
        self.listeners: dict[str, SocketServer] = {}
        self.server_id = ""
        self.lock = asyncio.Lock()
        self.stack = contextlib.AsyncExitStack()
        self.disconnected = False

    async def listen(
        self, session: ClientSession, key: str, kind: str = "socket", lookup=None
    ) -> SocketServer:
        async with self.lock:
            if self.disconnected:
                await self.aclose()
                self.disconnected = False
                self.server_id = ""
            if not self.server_id:
                async with contextlib.AsyncExitStack() as stack:
                    server_id = await self._start(stack)
                    self.stack = stack.pop_all()
                    self.server_id = server_id
            if key in self.listeners:
                msg = "socket already has a listener"
                raise anyio.BusyResourceError(msg)
            token = base64.b64encode(f"{self.params.session_token}:".encode()).decode()
            call = SocketListenerStub(session.grpc_channel).Listen(
                metadata=(("authorization", f"Basic {token}"),)
            )
            listener = SocketServer(self, key, call, kind, lookup)
            try:
                await call.write(
                    ListenRequest(listener_id=key, server_id=self.server_id)
                )
                ack = await call.read()
            except BaseException:
                call.cancel()
                self.listeners.pop(key, None)
                raise
            if ack is grpc.aio.EOF:
                self.listeners.pop(key, None)
                msg = "The engine closed the socket registration"
                raise anyio.BrokenResourceError(msg)
            call.add_done_callback(lambda _: listener.send.close())
            return listener

    async def _start(self, stack: contextlib.AsyncExitStack) -> str:
        if not hasattr(asyncio, "open_unix_connection"):
            msg = "socket.listen requires Unix socket support"
            raise NotImplementedError(msg)
        port = self.params.port
        token = base64.b64encode(f"{self.params.session_token}:".encode()).decode()
        reader, writer = await asyncio.open_connection("127.0.0.1", port)
        stack.callback(writer.close)
        writer.write(
            (
                f"GET /socketServer HTTP/1.1\r\nHost: 127.0.0.1:{port}\r\n"
                f"Authorization: Basic {token}\r\nConnection: Upgrade\r\n"
                "Upgrade: dagger-socket-v1\r\n\r\n"
            ).encode()
        )
        await writer.drain()
        status, *lines = (await reader.readuntil(b"\r\n\r\n")).decode().splitlines()
        headers = {
            key.lower(): value.strip()
            for line in lines
            if line
            for key, _, value in [line.partition(":")]
        }
        if (
            not status.startswith("HTTP/1.1 101 ")
            or headers.get("upgrade") != "dagger-socket-v1"
            or not headers.get("dagger-socket-server")
        ):
            msg = f"Socket server upgrade failed: {status}"
            raise anyio.BrokenResourceError(msg)

        # grpc.aio accepts listening addresses only. Bridge the upgraded
        # connection to a private local gRPC server. The application never
        # listens on a host port. The bridge does not decode any messages.
        temp = stack.enter_context(tempfile.TemporaryDirectory())
        path = Path(temp) / "rpc"
        server = grpc.aio.server()
        add_SocketServicer_to_server(self, server)
        add_GitHTTPAuthServicer_to_server(self, server)
        add_ContainerRegistryAuthServicer_to_server(self, server)
        server.add_insecure_port(f"unix:{path}")
        await server.start()
        stack.push_async_callback(server.stop, 0)
        upstream, downstream = await asyncio.open_unix_connection(path)
        stack.callback(downstream.close)
        path.unlink()
        writer.write(b"\x00")
        await writer.drain()
        tasks = [
            asyncio.create_task(_copy(reader, downstream)),
            asyncio.create_task(_copy(upstream, writer)),
        ]

        async def stop():
            for task in tasks:
                task.cancel()
            await asyncio.gather(*tasks, return_exceptions=True)

        stack.push_async_callback(stop)
        for task in tasks:
            task.add_done_callback(self._disconnected)
        return headers["dagger-socket-server"]

    def _disconnected(self, _task):
        self.disconnected = True
        for listener in self.listeners.values():
            listener.send.close()
            listener.registration.cancel()

    async def aclose(self) -> None:
        for listener in list(self.listeners.values()):
            await listener.aclose()
        await self.stack.aclose()

    async def _target(self, context, kind: str) -> SocketServer:
        ids = [
            value
            for name, value in context.invocation_metadata()
            if name == "dagger-object-id"
        ]
        target = self.listeners.get(ids[0]) if len(ids) == 1 else None
        if target is None or target.kind != kind:
            await context.abort(grpc.StatusCode.UNAVAILABLE, "native socket: no server")
        return target

    async def _credential(self, context, kind, response, *args):
        target = await self._target(context, kind)
        # Never forward upstream exceptions. They can include a credential.
        with contextlib.suppress(Exception):
            username, password = await target.lookup(*args)
            if password:
                return response(username=username, password=password)
        return await context.abort(
            grpc.StatusCode.PERMISSION_DENIED, "credential lookup failed"
        )

    async def GetGitCredential(self, request, context):  # noqa: N802
        return await self._credential(context, "git", GitCredential, request.url)

    async def GetRegistryCredential(self, request, context):  # noqa: N802
        return await self._credential(
            context,
            "registry",
            RegistryCredential,
            request.host,
            request.repository,
            request.push,
        )

    async def Connect(self, request_iterator, context):  # noqa: N802
        target = await self._target(context, "socket")
        await context.send_initial_metadata((("dagger-socket-connected", "true"),))
        accepted = _Accepted(context)
        try:
            await target.send.send(accepted)
            await accepted.done.wait()
        except (anyio.ClosedResourceError, anyio.BrokenResourceError):
            await context.abort(
                grpc.StatusCode.UNAVAILABLE, "native socket: listener closed"
            )
        finally:
            accepted.done.set()
