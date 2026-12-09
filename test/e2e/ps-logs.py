#!/usr/bin/env python3
"""Compare listing/filter rules and log windows with Docker on local minikube."""
import json
import datetime
import os
import re
import subprocess
import time

namespace = os.environ.get("DOCKUBE_NAMESPACE", "dockube-workloads")
base = [os.environ.get("DOCKUBE_BINARY", "./bin/dockube"), "--namespace", namespace]
prefix = f"e2e-ps-logs-{os.getpid()}"
names = []


def command(backend, args, **kwargs):
    kwargs.setdefault("timeout", 90)
    return subprocess.run(backend + args, capture_output=True, check=True, **kwargs).stdout


def cli(*args):
    return command(base, list(args))


def listing(backend, flags):
    return command(backend, ["ps", "-f", "name=^/" + prefix + "-", "--format", "{{.Names}}|{{.State}}"] + flags).decode().splitlines()


try:
    script = "trap 'exit 23' TERM; echo first; sleep 1; echo second; sleep 1; echo third; while :; do sleep 1; done"
    for suffix, mode, args, group in [("created", "create", ["true"], "a"),
                                       ("running", "run", ["sh", "-c", script], "b"),
                                       ("seven", "run", ["sh", "-c", "exit 7"], "a"),
                                       ("zero", "run", ["true"], "a")]:
        name = prefix + "-" + suffix
        names.append(name)
        flags = ["--name", name, "--label", "group=" + group, "--label", "shared=yes"]
        if mode == "run": flags = ["-d"] + flags
        for backend in [["docker"], base]:
            command(backend, [mode] + flags + ["busybox:1.36"] + args)
        if suffix in ["seven", "zero"]:
            cli("wait", name)
        time.sleep(1.1)  # Distinct API creation seconds for before/since comparisons.

    cases = [[], ["-a"], ["-f", "status=created"], ["-f", "status=exited"],
             ["-f", "status=created", "-f", "status=running"],
             ["-a", "-f", "exited=7"], ["-f", "exited=7"],
             ["-a", "-f", "label=group=a", "-f", "label=shared"],
             ["-a", "-f", "label=group=a", "-f", "label=group=b"],
             ["-a", "-f", "before=" + prefix + "-seven"],
             ["-a", "-f", "since=" + prefix + "-running"],
             ["-n", "2"], ["-n", "0"], ["-l"]]
    for flags in cases:
        expected = listing(["docker"], flags)
        actual = listing(base, flags)
        assert actual == expected, (flags, actual, expected)
    records = [json.loads(line) for line in cli("ps", "-a", "-f", "name=^/" + prefix + "-", "--format", "json").splitlines()]
    assert len(records) == 4 and {row["State"] for row in records} == {"created", "running", "exited"}
    ids = cli("ps", "-a", "-q", "-f", "name=^/" + prefix + "-").decode().splitlines()
    assert ids == [json.loads(cli("inspect", row["Names"]))[0]["Id"] for row in records]
    for ident in ids:
        assert cli("ps", "-a", "-q", "-f", "id=" + ident[:6]).decode().strip() == ident
    table = cli("ps", "-a", "-f", "name=^/" + prefix + "-", "--format", r"table {{.Names}}\t{{.State}}")
    assert table.startswith(b"NAMES") and b"\\t" not in table and b"running" in table
    groups = cli("ps", "-a", "-f", "name=^/" + prefix + "-", "--format", '{{.Names}}|{{.Label "group"}}').decode().splitlines()
    expected = command(["docker"], ["ps", "-a", "-f", "name=^/" + prefix + "-", "--format", '{{.Names}}|{{.Label "group"}}']).decode().splitlines()
    assert groups == expected, (groups, expected)
    invalid_name = prefix + "-reserved"
    invalid = subprocess.run(base + ["run", "-d", "--name", invalid_name, "-l", "dockube.io/compose-project=other", "busybox:1.36"], capture_output=True, timeout=30)
    assert invalid.returncode != 0 and b"reserved" in invalid.stderr
    missing = subprocess.run(["kubectl", "get", "dockercontainer", invalid_name, "-n", namespace], capture_output=True, timeout=30)
    assert missing.returncode != 0 and b"NotFound" in missing.stderr
    invalid = subprocess.run(base + ["ps", "-f", "since=" + names[0], "-f", "since=" + names[1]], capture_output=True, timeout=30)
    assert invalid.returncode != 0 and b"only one container reference" in invalid.stderr
    print("ps filter combinations, ordering, quiet/JSON/table/template output and label ownership checks passed", flush=True)

    name = prefix + "-running"
    deadline = time.monotonic() + 30
    while cli("logs", name) != b"first\nsecond\nthird\n":
        assert time.monotonic() < deadline
        time.sleep(0.2)
    for flags in [[], ["--tail", "2"], ["--tail", "0"], ["--tail", "all"], ["--tail=-2"], ["--tail=invalid"], ["--since", "0"], ["--since", "1.5h"], ["--until", "0"], ["--until", "0.0"], ["--until", "1970-01-01T00:00:00Z"], ["--since", ""], ["--until", ""]]:
        actual = cli("logs", *flags, name)
        expected = command(["docker"], ["logs"] + flags + [name])
        assert actual == expected, (flags, actual, expected)
    for backend in [["docker"], base]:
        stamped = command(backend, ["logs", "-t", name]).decode().splitlines()
        assert all(re.match(r"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{9}Z ", line) for line in stamped), stamped
        second = stamped[1].split(" ", 1)[0]
        assert command(backend, ["logs", "--since", second, "--until", second, name]) == b"second\n"
        assert command(backend, ["logs", "--tail", "2", "--until", second, name]) == b"second\n"
        whole, fraction = second[:-1].split(".")
        seconds = int(datetime.datetime.fromisoformat(whole + "+00:00").timestamp())
        nanos = int(fraction) + 1
        after_second = f"{seconds + nanos // 1000000000}.{nanos % 1000000000:09d}"
        assert command(backend, ["logs", "--since", after_second, name]) == b"third\n"
        future = f"{time.time() + 2:.9f}"
        began = time.monotonic()
        try:
            quiet = command(backend, ["logs", "-f", "--tail", "0", "--until", future, name], timeout=6)
            assert not quiet and time.monotonic() - began < 8
        except subprocess.TimeoutExpired:
            if backend != ["docker"]: raise
            print("reference Docker quiet-until stream stayed open; dockube must still enforce its deadline", flush=True)
    follower = subprocess.Popen(base + ["logs", "-f", "--tail", "0", name], stdout=subprocess.PIPE, stderr=subprocess.PIPE)
    try:
        time.sleep(0.5)
        assert follower.poll() is None
        follower.terminate()
        output, error = follower.communicate(timeout=10)
        assert follower.returncode != 0 and not output, (follower.returncode, output, error)
    finally:
        if follower.poll() is None:
            follower.kill()
            follower.communicate()
    # Verify follow/until parity with continuing output as well as the quiet case.
    heartbeat = prefix + "-heartbeat"
    names.append(heartbeat)
    for backend in [["docker"], base]:
        command(backend, ["run", "-d", "--name", heartbeat, "busybox:1.36", "sh", "-c", "while :; do echo heartbeat; sleep 1; done"])
    deadline = time.monotonic() + 30
    while cli("inspect", "-f", "{{.State.Running}}", heartbeat) != b"true\n":
        assert time.monotonic() < deadline
        time.sleep(0.2)
    for backend in [["docker"], base]:
        future = f"{time.time() + 2:.9f}"
        began = time.monotonic()
        output = command(backend, ["logs", "-f", "--tail", "0", "--until", future, heartbeat], timeout=8)
        assert output and set(output.splitlines()) == {b"heartbeat"} and time.monotonic() - began < 8
    large = prefix + "-large"
    names.append(large)
    for backend in [["docker"], base]:
        command(backend, ["run", "-d", "--name", large, "busybox:1.36", "sh", "-c", "head -c 131072 /dev/zero | tr '\\000' x; echo"])
        command(backend, ["wait", large])
        stamped = command(backend, ["logs", "-t", large])
        body = re.sub(rb"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d+Z ", b"", stamped)
        assert body == b"x" * 131072 + b"\n"
    assert cli("logs", "--since", "0", large) == b"x" * 131072 + b"\n"
    print("log tails, fractional timestamp windows, inclusive bounds, padded timestamps, quiet/active until deadlines and cancellation passed", flush=True)
finally:
    for name in names:
        subprocess.run(base + ["rm", "-f", name], capture_output=True, timeout=45)
        subprocess.run(["docker", "rm", "-f", name], capture_output=True, timeout=30)
