import pathlib
import random
import string
from datetime import datetime
from textwrap import dedent

import pytest

import dagger
from dagger import dag

pytestmark = [
    pytest.mark.anyio,
    pytest.mark.slow,
]


@pytest.fixture(autouse=True, scope="module")
async def _connection():
    async with dagger.connection(dagger.Config(retry=None)):
        yield


async def test_container(alpine_image: str, alpine_version: str):
    alpine = dag.container().from_(alpine_image)
    version = await alpine.with_exec(["cat", "/etc/alpine-release"]).stdout()

    assert version == f"{alpine_version}\n"


async def test_git_repository():
    repo = dag.git("https://github.com/dagger/dagger").tag("v0.3.0").tree()
    readme = await repo.file("README.md").contents()

    assert readme.split("\n")[0] == "## What is Dagger?"


async def test_container_build():
    repo = dag.git("https://github.com/dagger/dagger").tag("v0.3.0").tree()

    # proxy.golang.org sometimes resets a module download mid-stream, and Go's
    # default GOPROXY doesn't fall back on that. "|" falls back on any error.
    goproxy = "https://proxy.golang.org|https://proxy.golang.org|direct"
    stage = "AS build\n"
    dockerfile = await repo.file("Dockerfile").contents()
    assert stage in dockerfile
    dockerfile = dockerfile.replace(stage, f"{stage}ENV GOPROXY={goproxy}\n", 1)

    dagger_img = await repo.with_new_file("Dockerfile", dockerfile).docker_build()

    out = await dagger_img.with_exec(["dagger", "version"]).stdout()

    words = out.strip().split(" ")

    assert words[0] == "dagger"


async def test_input_arg(alpine_image: str):
    dockerfile = f"""\
    FROM {alpine_image}
    ARG SPAM=spam
    ENV SPAM=$SPAM
    CMD printenv
    """
    out = await (
        dag.directory()
        .with_new_file("Dockerfile", dockerfile)
        .docker_build(
            build_args=[dagger.BuildArg("SPAM", "egg")],
        )
        .with_exec([])
        .stdout()
    )
    assert "SPAM=egg" in out


async def test_optionals_in_input_fields():
    svc = dag.host().service([dagger.PortForward(8000)])
    field = svc._ctx.selections.pop()
    assert field.args == {"ports": [{"backend": 8000}]}


@pytest.mark.parametrize("val", ["spam", ""])
async def test_container_with_env_variable(alpine_image: str, val: str):
    out = await (
        dag.container()
        .from_(alpine_image)
        .with_env_variable("FOO", val)
        .with_exec(["sh", "-c", "echo -n $FOO"])
        .stdout()
    )
    assert out == val


async def test_container_with_mounted_directory(alpine_image: str):
    dir_ = (
        dag.directory()
        .with_new_file("hello.txt", "Hello, world!")
        .with_new_file("goodbye.txt", "Goodbye, world!")
    )

    container = dag.container().from_(alpine_image).with_mounted_directory("/mnt", dir_)

    out = await container.with_exec(["ls", "/mnt"]).stdout()

    assert out == dedent(
        """\
        goodbye.txt
        hello.txt
        """,
    )


async def test_container_with_mounted_cache(alpine_image: str):
    cache_key = "example-cache-" + "".join(random.choices(string.hexdigits, k=16))
    filename = datetime.now().strftime("%Y-%m-%d-%H-%M-%S")

    container = (
        dag.container()
        .from_(alpine_image)
        .with_mounted_cache("/cache", dag.cache_volume(cache_key))
    )

    out = ""
    for i in range(5):
        out = await container.with_exec(
            [
                "sh",
                "-c",
                f"echo $0 >> /cache/{filename}.txt; cat /cache/{filename}.txt",
                str(i),
            ],
        ).stdout()

    assert out == "0\n1\n2\n3\n4\n"


async def test_directory():
    dir_ = (
        dag.directory()
        .with_new_file("hello.txt", "Hello, world!")
        .with_new_file("goodbye.txt", "Goodbye, world!")
    )

    entries = await dir_.entries()

    assert entries == ["goodbye.txt", "hello.txt"]


async def test_host_directory():
    readme = await dag.host().directory(".").file("README.md").contents()
    assert "Dagger" in readme


async def test_object_sequence(alpine_image: str, tmp_path: pathlib.Path):
    # Test that a sequence of objects doesn't fail.
    # In this case, we're using Container.export's
    # platform_variants which is a Sequence[Container].
    variants = [
        dag.container(platform=dagger.Platform(platform))
        .from_(alpine_image)
        .with_exec(["uname", "-m"])
        for platform in ("linux/amd64", "linux/arm64")
    ]
    await dag.container().export(
        path=str(tmp_path / "export.tar.gz"),
        platform_variants=variants,
    )


async def test_container_with(alpine_image: str):
    def env(ctr: dagger.Container):
        return ctr.with_env_variable("FOO", "bar")

    def secret(token: str):
        def _secret(ctr: dagger.Container):
            return ctr.with_secret_variable("TOKEN", dag.set_secret("TOKEN", token))

        return _secret

    await (
        dag.container()
        .from_(alpine_image)
        .with_(env)
        .with_(secret("baz"))
        .with_exec(["sh", "-c", "test $FOO = bar && test $TOKEN = baz"])
        .sync()
    )


async def test_container_sync(alpine_image: str):
    base = dag.container().from_(alpine_image)

    # short cirtcut
    with pytest.raises(dagger.QueryError, match="exit code: 1"):
        await base.with_exec(["foobar"]).sync()

    # chaining
    out = await (await base.with_exec(["echo", "spam"]).sync()).stdout()
    assert out == "spam\n"


async def test_container_awaitable(alpine_image: str):
    base = dag.container().from_(alpine_image)

    # short cirtcut
    with pytest.raises(dagger.QueryError, match="exit code: 1"):
        await base.with_exec(["foobar"])

    # chaining
    out = await (await base.with_exec(["echo", "spam"])).stdout()
    assert out == "spam\n"


async def test_directory_sync():
    # This feature is tested in core, we're just testing if
    # sync in different types work.
    base = dag.directory().with_new_file("foo", "bar")

    # short cirtcut
    with pytest.raises(dagger.QueryError, match="no such file or directory"):
        await base.directory("foobar").sync()

    # chaining
    entries = await (await base.sync()).entries()
    assert entries == ["foo"]


async def test_return_list_of_objects(alpine_image: str):
    envs = await dag.container().from_(alpine_image).env_variables()
    assert await envs[0].name() == "PATH"


async def test_return_nullable_object():
    # Directory.stat is a nullable object field that returns the object for
    # a path that exists.
    stat = await dag.directory().with_new_file("f", "data").stat("f")
    assert stat is not None
    assert await stat.name() == "f"
    assert await stat.size() == 4

    # TypeDef.as_object returns the object when the type is an object.
    obj = await dag.type_def().with_object("Foo").as_object()
    assert obj is not None
    assert await obj.name() == "Foo"


async def test_return_nullable_object_null():
    # TypeDef.as_object is null when the type isn't an object.
    type_def = dag.type_def().with_kind(dagger.TypeDefKind.STRING_KIND)
    assert await type_def.as_object() is None


async def test_service_start_stop(alpine_image: str):
    svc = (
        dag.host()
        .directory("runtime/images/base", include=["Dockerfile"])
        .docker_build()
        .with_workdir("/work")
        .with_new_file("index.html", "foobar")
        .with_exposed_port(8080)
        .as_service(args=["python", "-m", "http.server", "8080"])
    )
    try:
        svc = await svc.start()
        out = await (
            dag.container()
            .from_(alpine_image)
            .with_service_binding("www", svc)
            .with_exec(["wget", "-O-", "http://www:8080"])
            .stdout()
        )
    finally:
        await svc.stop()

    assert out == "foobar"


async def test_socket(alpine_image: str):
    from dagger import socket

    server = (
        dag.container().from_(alpine_image).as_stdio_server(args=["tr", "a-z", "A-Z"])
    )
    async with await socket.dial(server.socket()) as stream:
        await stream.send(b"hello")
        await stream.send_eof()
        assert b"".join([data async for data in stream]) == b"HELLO"


async def test_socket_forward(alpine_image: str):
    import anyio
    from anyio.abc import SocketAttribute

    from dagger import socket

    sock = dag.container().from_(alpine_image).as_stdio_server(args=["cat"]).socket()
    listener = await anyio.create_tcp_listener(local_host="127.0.0.1")
    port = listener.extra(SocketAttribute.local_port)
    with anyio.fail_after(30):
        async with anyio.create_task_group() as tg:
            tg.start_soon(socket.forward, listener, sock)
            async with await anyio.connect_tcp("127.0.0.1", port) as client:
                await client.send(b"hello")
                await client.send_eof()
                assert b"".join([data async for data in client]) == b"hello"
            tg.cancel_scope.cancel()


async def test_socket_listen(alpine_image: str):
    import anyio

    from dagger import socket

    async def serve_http(listener):
        async with await listener.accept() as conn:
            assert (await conn.receive()).startswith(b"GET ")
            await conn.send(b"HTTP/1.0 200 OK\r\nContent-Length: 5\r\n\r\nhello")
            await conn.send_eof()

    async def reply(listener):
        async with await listener.accept() as conn:
            await conn.send(b"ready")
            await conn.send_eof()
            assert b"".join([data async for data in conn]) == b"reply"

    with anyio.fail_after(45):
        web = await dag.socket_listener()
        other = await dag.socket_listener()
        sock = web.socket()
        before = await sock.id()
        listener_id = await web.id()
        assert before != listener_id
        assert listener_id != await other.id()
        async with (
            await socket.listen(web) as first,
            await socket.listen(other) as second,
            anyio.create_task_group() as group,
        ):
            group.start_soon(serve_http, first)
            group.start_soon(reply, second)
            svc = dag.service().with_endpoint(
                "http", web.socket().as_service_endpoint().with_tcp_port(8000)
            )
            async with await socket.dial(other.socket()) as client:
                assert b"".join([data async for data in client]) == b"ready"
                await client.send(b"reply")
                await client.send_eof()
            out = await (
                dag.container()
                .from_(alpine_image)
                .with_service_binding("app", svc)
                .with_exec(["wget", "-qO-", "http://app:8000"])
                .stdout()
            )
            assert out == "hello"
        with pytest.raises(socket.SocketError, match="no server"):
            await socket.dial(sock)
        async with await socket.listen(web):
            assert await web.id() == listener_id
            assert await web.socket().id() == before
        with pytest.raises(TypeError, match="Expected a SocketListener"):
            await socket.listen(sock)  # type: ignore[arg-type]
