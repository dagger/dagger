import asyncio
from unittest.mock import AsyncMock, Mock

import anyio
import graphql
import grpc
import pytest
from anyio.abc import SocketAttribute

import dagger
from dagger import socket
from dagger.client._core import Context
from dagger.client._session import ConnectParams, SingleConnection
from dagger.client.stream_pb2 import ConnectionData
from dagger.client.stream_pb2_grpc import SocketServicer, add_SocketServicer_to_server

pytestmark = pytest.mark.anyio


class _Server(SocketServicer):
    async def Connect(self, requests, context):  # noqa: N802
        headers = dict(context.invocation_metadata())
        if headers.get("authorization") != "Basic dGVzdDo=":
            await context.abort(grpc.StatusCode.UNAUTHENTICATED, "invalid token")
        target = headers["dagger-object-id"]
        if target == "reject":
            await context.abort(grpc.StatusCode.UNAVAILABLE, "refused")
        if target == "wait":
            await anyio.sleep_forever()
        await context.send_initial_metadata((("dagger-socket-connected", "true"),))
        if target == "abort":
            yield ConnectionData(data=b"partial")
            await context.abort(grpc.StatusCode.ABORTED, "process failed")
        if target == "stall":
            await anyio.sleep_forever()
        if target == "half":
            yield ConnectionData(close_write=True)
            self.reply = b"".join([message.data async for message in requests])
            return
        async for message in requests:
            yield message
        yield ConnectionData(close_write=True)


@pytest.fixture(autouse=True, scope="module")
async def _module_loop():
    # anyio gives each test its own event loop unless a wider-scoped async
    # fixture is active. grpc.aio keeps one completion-event queue per process.
    # An event for a call cancelled at the very end of a test can arrive after
    # that test's loop has closed. The next loop to wake up takes the event,
    # fails to hand it to the closed loop and raises "Event loop is closed" in
    # whatever fixture or test is running. One loop for the file avoids this.
    return asyncio.get_running_loop()


@pytest.fixture
async def session(monkeypatch: pytest.MonkeyPatch):
    service = _Server()
    server = grpc.aio.server()
    add_SocketServicer_to_server(service, server)
    port = server.add_insecure_port("127.0.0.1:0")
    await server.start()
    connection = SingleConnection(ConnectParams(port=port, session_token="test"))

    def target(name: str):
        sock = dagger.Socket(Context(conn=connection))
        monkeypatch.setattr(sock, "id", AsyncMock(return_value=name))
        return sock

    try:
        with anyio.fail_after(10):
            yield target, service
    finally:
        await connection.close()
        await server.stop(0)


async def test_listener_identity():
    created = 0

    async def execute(request):
        nonlocal created
        query = graphql.print_ast(request.document)
        if "socketListener" in query:
            created += 1
            await anyio.lowlevel.checkpoint()
            return {"socketListener": f"listener-{created}"}
        assert 'node(id: "listener-1")' in query
        if "socket {" in query:
            return {"node": {"socket": {"id": "socket-1"}}}
        return {"node": {"id": "listener-1"}}

    conn = Mock()
    schema = graphql.build_schema("""
        type Query { socketListener: ID!, node(id: ID!): Node }
        interface Node { id: ID! }
        type SocketListener implements Node { id: ID!, socket: Socket! }
        type Socket implements Node { id: ID! }
    """)
    conn.session.get_schema = AsyncMock(return_value=schema)
    conn.session.execute = execute
    listener = await dagger.Client(Context(conn=conn)).socket_listener()
    assert created == 1
    sock = listener.socket()
    ids = await asyncio.gather(sock.id(), listener.id(), listener.socket().id())
    assert ids == ["socket-1", "listener-1", "socket-1"]
    assert created == 1


async def test_half_close(session):
    target, server = session
    async with await socket.dial(target("half")) as stream:
        with pytest.raises(anyio.EndOfStream):
            await stream.receive()
        await stream.send(b"reply")
        await stream.send_eof()
    assert server.reply == b"reply"


async def test_status(session):
    target, _ = session
    with pytest.raises(socket.SocketError, match="refused") as err:
        await socket.dial(target("reject"))
    assert err.value.code == grpc.StatusCode.UNAVAILABLE
    async with await socket.dial(target("abort")) as stream:
        assert await stream.receive() == b"partial"
        with pytest.raises(socket.SocketError, match="process failed") as err:
            await stream.receive()
        assert err.value.code == grpc.StatusCode.ABORTED


async def test_cancel_dial(session):
    target, _ = session
    with anyio.move_on_after(0.1) as scope:
        await socket.dial(target("wait"))
    assert scope.cancelled_caught
    async with await socket.dial(target("echo")) as stream:
        await stream.send(b"still active")
        assert await stream.receive() == b"still active"


async def test_backpressure(session):
    target, _ = session
    async with (
        await socket.dial(target("stall")) as slow,
        anyio.create_task_group() as tg,
    ):
        sent = anyio.Event()

        async def write():
            await slow.send(b"x" * (16 << 20))
            sent.set()

        tg.start_soon(write)
        with anyio.move_on_after(0.25):
            await sent.wait()
        assert not sent.is_set()
        async with await socket.dial(target("echo")) as fast:
            await fast.send(b"hello")
            await fast.send_eof()
            assert await fast.receive(2) == b"he"
            assert await fast.receive() == b"llo"
            with pytest.raises(anyio.EndOfStream):
                await fast.receive()
        tg.cancel_scope.cancel()


@pytest.mark.parametrize("stop", ["cancel", "close"])
async def test_forward(session, stop):
    target, _ = session
    listener = await anyio.create_tcp_listener(local_host="127.0.0.1")
    port = listener.extra(SocketAttribute.local_port)
    async with await anyio.connect_tcp("127.0.0.1", port) as first:
        async with anyio.create_task_group() as tg:
            tg.start_soon(socket.forward, listener, target("echo"))
            await first.send(b"a")
            assert await first.receive() == b"a"
            async with await anyio.connect_tcp("127.0.0.1", port) as second:
                await second.send(b"b")
                await second.send_eof()
                assert await second.receive() == b"b"
                with pytest.raises(anyio.EndOfStream):
                    await second.receive()
            if stop == "cancel":
                tg.cancel_scope.cancel()
            else:
                await listener.aclose()
        with pytest.raises(anyio.EndOfStream):
            await first.receive()


async def test_auth_dispatch():
    from dagger.client._reverse import ReverseServer, SocketServer
    from dagger.client.git_auth_pb2 import GitCredentialRequest
    from dagger.client.registry_auth_pb2 import RegistryCredentialRequest

    server = ReverseServer(ConnectParams(port=1, session_token="test"))
    context = Mock()
    context.abort = AsyncMock(side_effect=RuntimeError("denied"))
    context.invocation_metadata.return_value = (("dagger-object-id", "app"),)
    git = AsyncMock(return_value=("app", "token"))
    registry = AsyncMock(return_value=("user", "password"))
    async with (
        SocketServer(server, "app", Mock(), "git", git),
        SocketServer(server, "registry", Mock(), "registry", registry),
    ):
        req = GitCredentialRequest(url="https://git.example/org/repo")
        result = await server.GetGitCredential(req, context)
        git.assert_awaited_once_with(req.url)
        assert result.password == "token"
        reg = RegistryCredentialRequest(
            host="example.org", repository="image", push=True
        )
        with pytest.raises(RuntimeError, match="denied"):
            await server.GetRegistryCredential(reg, context)
        registry.assert_not_called()
        context.invocation_metadata.return_value = (("dagger-object-id", "registry"),)
        result = await server.GetRegistryCredential(reg, context)
        registry.assert_awaited_once_with("example.org", "image", True)
        assert result.username == "user"
        registry.side_effect = ValueError("sensitive failure")
        with pytest.raises(RuntimeError, match="denied"):
            await server.GetRegistryCredential(reg, context)
        context.abort.assert_awaited_with(
            grpc.StatusCode.PERMISSION_DENIED, "credential lookup failed"
        )
