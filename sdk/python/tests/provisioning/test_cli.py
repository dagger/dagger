import base64
import io
import json
import subprocess
import sys

import httpx
import pytest
from pytest_httpx import HTTPXMock
from pytest_subprocess.fake_process import FakeProcess

import dagger
from dagger._engine._version import CLI_VERSION
from dagger.provisioning import _session as session


def test_getting_connect_params(fp: FakeProcess):
    fp.register(
        ["dagger", "session", fp.any()],
        stdout=['{"port":50004,"session_token":"abc"}', ""],
    )
    with session.start_cli_session_sync(dagger.Config(), "dagger") as conn:
        assert conn.url == httpx.URL("http://127.0.0.1:50004/query")
        assert conn.port == 50004
        assert conn.session_token == "abc"


def test_load_workspace_modules_flag(fp: FakeProcess):
    fp.register(
        [
            "dagger",
            "session",
            "--label",
            fp.any(),
            "--label",
            fp.any(),
            "--load-workspace-modules",
        ],
        stdout=['{"port":50004,"session_token":"abc"}', ""],
    )
    with session.start_cli_session_sync(
        dagger.Config(load_workspace_modules=True),
        "dagger",
    ) as conn:
        assert conn.port == 50004
        assert conn.session_token == "abc"


@pytest.mark.parametrize("config_args", [{"log_output": sys.stderr}, {}])
@pytest.mark.parametrize(
    "call_kwargs",
    [
        {"stderr": ["Error: buildkit failed to respond", ""], "returncode": 1},
        {
            "stderr": ['Error: unknown command "session" for "dagger"', ""],
            "returncode": 1,
        },
        {"stdout": []},
        {"stdout": ['{"port":50004}', ""]},
        {"stdout": ['{"port":"abc","session_token":"abc"}', ""]},
        {"stdout": ['{"port":"","session_token":"abc"}', ""]},
        {"stdout": ['{"port":0,"session_token":"abc"}', ""]},
        {"stdout": ['{"session_token":"abc"}', ""]},
        {"stdout": ["dagger devel", ""]},
        {"stdout": ["50004", ""]},
    ],
)
def test_cli_exec_errors(config_args: dict, call_kwargs: dict, fp: FakeProcess):
    fp.register(
        ["dagger", "session", fp.any()],
        **call_kwargs,
    )
    with (
        pytest.raises(
            dagger.ProvisionError,
            match="Failed to start Dagger engine session",
        ),
        session.start_cli_session_sync(
            dagger.Config(**config_args),
            "dagger",
        ),
    ):
        ...


def test_log_output_stringio(fp: FakeProcess):
    """Test that in-memory streams like StringIO work as log_output."""
    buffer = io.StringIO()
    fp.register(
        ["dagger", "session", fp.any()],
        stdout=['{"port":50004,"session_token":"abc"}', ""],
        stderr=["some log output\n", ""],
    )
    with session.start_cli_session_sync(
        dagger.Config(log_output=buffer),
        "dagger",
    ) as conn:
        assert conn.port == 50004
        assert conn.session_token == "abc"


def test_log_output_with_real_file_descriptor(fp: FakeProcess):
    """Test that streams with fileno() (like sys.stderr) still work."""
    fp.register(
        ["dagger", "session", fp.any()],
        stdout=['{"port":50004,"session_token":"abc"}', ""],
    )
    with session.start_cli_session_sync(
        dagger.Config(log_output=sys.stderr),
        "dagger",
    ) as conn:
        assert conn.port == 50004
        assert conn.session_token == "abc"


def test_has_fileno():
    """Test _has_fileno helper function."""
    assert not session._has_fileno(io.StringIO())
    assert session._has_fileno(sys.stderr)


def test_stderr(fp: FakeProcess):
    fp.register(
        ["dagger", "session", fp.any()],
        stderr=["Error: buildkit failed to respond", ""],
        returncode=1,
    )
    with (
        pytest.raises(
            dagger.ProvisionError,
            match="buildkit failed to respond",
        ),
        session.start_cli_session_sync(
            dagger.Config(),
            "dagger",
        ),
    ):
        ...


def test_stderr_on_close(fp: FakeProcess):
    """The CLI's stderr is reported when the session fails at close."""
    fp.register(["dagger", "session"], returncode=1)
    proc = subprocess.Popen(["dagger", "session"], encoding="utf-8")
    tail = session._TailBuffer()
    tail.write("Error: shutdown session metrics: context canceled\n")
    started = session._StartedSession(proc=proc, stderr_tail=tail)
    with pytest.raises(
        dagger.ProvisionError,
        match="shutdown session metrics: context canceled",
    ):
        session.Pclose(proc, session=started).__exit__(None, None, None)


@pytest.mark.anyio
async def test_inherited_workspace_modules(
    monkeypatch: pytest.MonkeyPatch, httpx_mock: HTTPXMock
):
    monkeypatch.setenv("DAGGER_SESSION_PORT", "3000")
    monkeypatch.setenv("DAGGER_SESSION_TOKEN", "secret")
    httpx_mock.add_exception(httpx.ConnectError("stop after introspection"))

    with pytest.raises(dagger.ClientConnectionError):
        async with dagger.Connection(dagger.Config(load_workspace_modules=True)):
            ...

    request = httpx_mock.get_request()
    assert request
    metadata = json.loads(base64.b64decode(request.headers["X-Dagger-Client-Metadata"]))
    assert metadata["client_version"] == CLI_VERSION
    assert metadata["client_id"]
    assert metadata["load_workspace_modules"] is True
