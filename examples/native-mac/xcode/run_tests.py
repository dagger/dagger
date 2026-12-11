"""Run compiled Xcode tests and keep the native result bundle and attachments."""

# Xcode commands use argument lists. The test identifiers are never shell code.
# ruff: noqa: S603
import json
import subprocess
import sys
from pathlib import Path


def iphone(runtimes):
    ios = [rt for rt in runtimes if rt["isAvailable"] and rt["platform"] == "iOS"]
    if not ios:
        sys.exit("The selected Xcode has no available iOS simulator runtime")
    runtime = max(ios, key=lambda rt: tuple(map(int, rt["version"].split("."))))
    for device in runtime["supportedDeviceTypes"]:
        if device["name"].startswith("iPhone"):
            return device["identifier"], runtime["identifier"]
    sys.exit(f"No iPhone device type for {runtime['name']}")


def simulator(mode, spec, *tests):
    simctl = ["/usr/bin/xcrun", "simctl"]
    runtimes = json.loads(subprocess.check_output([*simctl, "list", "runtimes", "-j"]))
    device, runtime = iphone(runtimes["runtimes"])
    udid = subprocess.check_output(
        [*simctl, "create", "Dagger", device, runtime], text=True
    ).strip()
    try:
        command = [
            "/usr/bin/xcodebuild",
            "test-without-building",
            "-xctestrun",
            str(Path("products") / spec),
            "-destination",
            f"platform=iOS Simulator,id={udid}",
            "-parallel-testing-enabled",
            "NO",
        ]
        if mode == "discover":
            subprocess.run(
                [
                    *command,
                    "-enumerate-tests",
                    "-test-enumeration-style",
                    "flat",
                    "-test-enumeration-format",
                    "text",
                    "-test-enumeration-output-path",
                    "tests.txt",
                ],
                check=True,
            )
            return
        if not tests:
            sys.exit("Refusing to run a batch without test identifiers")
        status = run_tests([*command, *(f"-only-testing:{test}" for test in tests)])
        if mode == "check":
            if status:
                sys.exit(status)
            records = Path("report/cases.jsonl")
            if not records.exists() or not records.stat().st_size:
                sys.exit("Xcode did not report tests. Read report/xcresulttool.log.")
    finally:
        # A private VM is discarded after the command. Keep the test status
        # and diagnostics even when CoreSimulator fails during cleanup.
        subprocess.run([*simctl, "delete", udid], check=False)


def collect_cases(nodes, cases):
    for node in nodes:
        if node.get("nodeType") == "Test Case":
            identifier = node.get("nodeIdentifierURL") or node["nodeIdentifier"]
            cases.setdefault(identifier, []).append(node["result"])
        else:
            collect_cases(node.get("children", []), cases)


def run_tests(command):
    report = Path("report")
    report.mkdir()
    bundle = report / "Tests.xcresult"
    with (
        (report / "xcodebuild.log").open("wb") as log,
        subprocess.Popen(
            [*command, "-resultBundlePath", str(bundle)],
            stdout=subprocess.PIPE,
            stderr=subprocess.STDOUT,
        ) as run,
    ):
        for line in run.stdout:
            log.write(line)
            sys.stdout.buffer.write(line)
            sys.stdout.buffer.flush()
    (report / "exit-code").write_text(f"{run.returncode}\n")
    if bundle.is_dir():
        inspect_bundle(report, bundle)
    elif run.returncode == 0:
        sys.exit("xcodebuild succeeded without producing a result bundle")
    return run.returncode


def inspect_bundle(report, bundle):
    tool = ["/usr/bin/xcrun", "xcresulttool"]
    with (
        (report / "tests.json").open("wb") as output,
        (report / "xcresulttool.log").open("wb") as log,
    ):
        inspect = subprocess.run(
            [
                *tool,
                "get",
                "test-results",
                "tests",
                "--path",
                str(bundle),
                "--format",
                "json",
            ],
            stdout=output,
            stderr=log,
            check=False,
        )
        # Attachments include screenshots. Xcode's manifest maps each file to its test.
        subprocess.run(
            [
                *tool,
                "export",
                "attachments",
                "--path",
                str(bundle),
                "--output-path",
                str(report / "attachments"),
            ],
            stdout=log,
            stderr=log,
            check=False,
        )
    if inspect.returncode:
        # Preserve the original bundle even when this Xcode cannot read it.
        return
    cases = {}
    try:
        collect_cases(
            json.loads((report / "tests.json").read_bytes())["testNodes"], cases
        )
    except (ValueError, TypeError, KeyError, AttributeError) as exc:
        # A partial bundle can contain an incomplete test tree. Keep it for inspection.
        with (report / "xcresulttool.log").open("a") as log:
            print(f"Unable to read the Xcode test tree: {exc}", file=log)
        return
    with (report / "cases.jsonl").open("w") as output:
        for identifier, results in sorted(cases.items()):
            print(json.dumps([identifier, *results]), file=output)
            sys.stdout.write(f"{identifier} {', '.join(results)}\n")


if __name__ == "__main__":
    if sys.argv[1] in ("discover", "check", "report"):
        simulator(*sys.argv[1:])
    else:
        run_tests(sys.argv[1:])
