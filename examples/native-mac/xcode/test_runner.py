"""Exercise the iOS runner without Xcode or a VM."""

import json
import subprocess
import sys
from pathlib import Path
from unittest.mock import Mock

import pytest
import run_tests as runner

XCODE_FAILURE = 65


@pytest.fixture
def simulator(tmp_path, monkeypatch):
    monkeypatch.chdir(tmp_path)
    runtimes = [
        {"platform": "tvOS", "version": "19.0", "isAvailable": True},
        {"platform": "iOS", "version": "18.11", "isAvailable": False},
        {"platform": "iOS", "version": "18.9", "isAvailable": True},
        {
            "platform": "iOS",
            "version": "18.10",
            "isAvailable": True,
            "identifier": "ios18",
            "supportedDeviceTypes": [
                {"name": "iPad"},
                {"name": "iPhone 16", "identifier": "phone"},
            ],
        },
    ]
    devices = Mock(side_effect=[json.dumps({"runtimes": runtimes}), "DEVICE\n"])
    commands = Mock()
    monkeypatch.setattr(subprocess, "check_output", devices)
    monkeypatch.setattr(subprocess, "run", commands)
    yield commands
    assert devices.call_args.args[0][-2:] == ["phone", "ios18"]
    assert commands.call_args.args[0][-2:] == ["delete", "DEVICE"]
    assert not commands.call_args.kwargs["check"]


def test_discovery(simulator):
    runner.simulator("discover", "Shared Plan.xctestrun")
    command = simulator.call_args_list[0].args[0]
    assert "test-without-building" in command
    assert "products/Shared Plan.xctestrun" in command
    assert "platform=iOS Simulator,id=DEVICE" in command
    assert "-enumerate-tests" in command
    assert "flat" in command


def test_unavailable():
    with pytest.raises(SystemExit, match="no available iOS"):
        runner.iphone([])


@pytest.mark.usefixtures("simulator")
def test_check_preserves_failure(monkeypatch):
    run = Mock(return_value=XCODE_FAILURE)
    monkeypatch.setattr(runner, "run_tests", run)
    with pytest.raises(SystemExit) as failure:
        runner.simulator("check", "CI.xctestrun", "UI/A/one", "UI/A/two")
    assert failure.value.code == XCODE_FAILURE
    assert run.call_args.args[0][-2:] == [
        "-only-testing:UI/A/one",
        "-only-testing:UI/A/two",
    ]


@pytest.mark.usefixtures("simulator")
def test_report_keeps_failed_results(monkeypatch):
    run = Mock(return_value=XCODE_FAILURE)
    monkeypatch.setattr(runner, "run_tests", run)
    runner.simulator("report", "CI.xctestrun", "UI/A/one")
    run.assert_called_once()


@pytest.mark.usefixtures("simulator")
def test_missing_results_fail_the_check(monkeypatch):
    monkeypatch.setattr(runner, "run_tests", Mock(return_value=0))
    with pytest.raises(SystemExit, match="did not report"):
        runner.simulator("check", "CI.xctestrun", "UI/A/one")


def test_failure_without_bundle(tmp_path, monkeypatch):
    monkeypatch.chdir(tmp_path)
    status = runner.run_tests([sys.executable, "-c", "print('build error'); exit(65)"])
    assert status == XCODE_FAILURE
    assert Path("report/exit-code").read_text() == "65\n"
    assert Path("report/xcodebuild.log").read_text() == "build error\n"


def test_repeated_test_and_attachments(tmp_path, monkeypatch):
    case = {"nodeType": "Test Case", "nodeIdentifierURL": "test://UI/A/one"}
    tree = {
        "testNodes": [
            {
                "children": [
                    dict(case, result="Failed"),
                    dict(case, result="Passed"),
                ]
            }
        ]
    }

    def xcresulttool(command, stdout, **kwargs):
        if "get" in command:
            stdout.write(json.dumps(tree).encode())
        else:
            assert "attachments" in command
            assert command[-2:] == ["--output-path", str(tmp_path / "attachments")]
            (tmp_path / "attachments").mkdir()
        return subprocess.CompletedProcess(command, 0)

    monkeypatch.setattr(subprocess, "run", xcresulttool)
    runner.inspect_bundle(tmp_path, Path("Tests.xcresult"))
    assert (tmp_path / "attachments").is_dir()
    assert json.loads((tmp_path / "cases.jsonl").read_text()) == [
        "test://UI/A/one",
        "Failed",
        "Passed",
    ]
