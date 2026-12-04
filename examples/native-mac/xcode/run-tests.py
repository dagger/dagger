"""Keep xcodebuild diagnostics and collect per-test results from Xcode 16 or newer."""

import json
from pathlib import Path
import subprocess
import sys


def collect_cases(nodes, cases):
    for node in nodes:
        if node.get("nodeType") == "Test Case":
            identifier = node.get("nodeIdentifierURL") or node["nodeIdentifier"]
            cases.setdefault(identifier, []).append(node["result"])
        else:
            collect_cases(node.get("children", []), cases)


def main(command):
    report = Path("report")
    report.mkdir()
    bundle = report / "Tests.xcresult"
    with (report / "xcodebuild.log").open("wb") as log:
        run = subprocess.run(
            [*command, "-resultBundlePath", str(bundle)],
            stdout=log, stderr=subprocess.STDOUT, check=False,
        )
    (report / "exit-code").write_text(f"{run.returncode}\n")
    if not bundle.is_dir():
        if run.returncode == 0:
            raise RuntimeError("xcodebuild succeeded without producing a result bundle")
        return
    with (report / "tests.json").open("wb") as output, (report / "xcresulttool.log").open("wb") as log:
        inspect = subprocess.run(
            ["/usr/bin/xcrun", "xcresulttool", "get", "test-results", "tests",
             "--path", str(bundle), "--format", "json"],
            stdout=output, stderr=log, check=False,
        )
    if inspect.returncode:
        # Preserve the original bundle even when this Xcode cannot read it.
        return
    cases = {}
    try:
        collect_cases(json.loads((report / "tests.json").read_bytes())["testNodes"], cases)
    except (ValueError, TypeError, KeyError, AttributeError) as exc:
        # A partial bundle can contain an incomplete test tree. Keep it for inspection.
        with (report / "xcresulttool.log").open("a") as log:
            print(f"Unable to read the Xcode test tree: {exc}", file=log)
        return
    with (report / "cases.jsonl").open("w") as output:
        for identifier, results in sorted(cases.items()):
            print(json.dumps([identifier, *results]), file=output)


if __name__ == "__main__":
    main(sys.argv[1:])
