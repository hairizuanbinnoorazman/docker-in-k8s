#!/usr/bin/env python3
"""Stop timeout overrides, guarded removal and lifecycle identity on minikube."""
import json
import os
import pathlib
import tempfile
import subprocess
import time

namespace = os.environ.get("DOCKUBE_NAMESPACE", "dockube-workloads")
base = [os.environ.get("DOCKUBE_BINARY", "./bin/dockube"), "--namespace", namespace]
prefix = f"e2e-controls-{os.getpid()}"
names = []


def call(backend, *args, check=True):
    return subprocess.run(backend + list(args), capture_output=True, check=check, timeout=120)


def cli(*args, **kwargs):
    return call(base, *args, **kwargs)


def inspect(name):
    return json.loads(cli("inspect", name).stdout)[0]


def ready(name):
    subprocess.run(["kubectl", "wait", "--for=jsonpath={.status.phase}=Running", "dockercontainer/" + name,
                    "-n", namespace, "--timeout=90s"], capture_output=True, check=True, timeout=95)
    deadline = time.monotonic() + 30
    while b"trap-ready" not in cli("logs", name).stdout:
        assert time.monotonic() < deadline
        time.sleep(0.2)


def pair(suffix, timeout, trap):
    name = prefix + "-" + suffix
    names.append(name)
    script = f"trap '{trap}' TERM; echo trap-ready; while :; do sleep 1; done"
    for backend in [["docker"], base]:
        call(backend, "run", "-d", "--name", name, "--stop-timeout", str(timeout), "busybox:1.36", "sh", "-c", script)
    ready(name)
    return name


def stop_pair(name, flags, expected):
    results = []
    for backend in [["docker"], base]:
        started = time.monotonic()
        call(backend, "stop", *flags, name)
        code = int(call(backend, "wait", name).stdout)
        results.append(code)
        assert time.monotonic() - started < 25, "stop exceeded requested grace plus controller overhead"
    assert results == [expected, expected], (name, flags, results, inspect(name))


try:
    # Default refusal and default stored timeout; force is an explicit choice.
    name = pair("default", 1, "")
    original = inspect(name)
    for backend in [["docker"], base]:
        denied = call(backend, "rm", name, check=False)
        assert denied.returncode != 0, "plain rm deleted an active process"
    assert inspect(name)["Dockube"]["ExecutionID"] == original["Dockube"]["ExecutionID"]
    stop_pair(name, [], 137)
    assert inspect(name)["Dockube"]["StopTimeoutSeconds"] == 1 and inspect(name)["Config"]["StopTimeout"] == 1
    for backend in [["docker"], base]: call(backend, "rm", name)

    # An override can extend the Pod's stored grace; it is not persistent.
    name = pair("override", 3, "sleep 5; exit 23")
    stable_id = inspect(name)["Id"]
    stop_pair(name, ["-t", "8"], 23)
    assert inspect(name)["Dockube"]["StopTimeoutSeconds"] == 3
    assert inspect(name)["Dockube"]["StopGracePeriodSeconds"] == 8
    for backend in [["docker"], base]: call(backend, "start", name)
    ready(name)
    assert inspect(name)["Id"] == stable_id and inspect(name)["Dockube"]["StopGracePeriodSeconds"] is None
    stop_pair(name, [], 137)

    # Kubernetes may enforce a minimum graceful runtime stop even for API zero.
    name = pair("zero", 10, "sleep 1; exit 23")
    actual = []
    for backend in [["docker"], base]:
        call(backend, "stop", "--timeout", "0", name)
        actual.append(int(call(backend, "wait", name).stdout))
    assert actual[0] == 137 and actual[1] in [23, 137], actual
    if actual[1] != actual[0]:
        print(f"runtime limitation: zero API grace returned Docker/dockube codes {actual}; Kubernetes sent a graceful stop", flush=True)

    name = pair("restart", 8, "")
    old_uid = inspect(name)["Dockube"]["ExecutionID"]
    for backend in [["docker"], base]: call(backend, "restart", "--time", "1", name)
    ready(name)
    assert inspect(name)["Dockube"]["ExecutionID"] != old_uid
    assert inspect(name)["Dockube"]["StopTimeoutSeconds"] == 8 and inspect(name)["Dockube"]["StopGracePeriodSeconds"] is None
    for backend in [["docker"], base]: call(backend, "rm", "-f", name)
    assert cli("inspect", name, check=False).returncode != 0

    # Batch rm continues after an active/invalid target, removing later safe targets.
    active = pair("batch-active", 1, "")
    created = []
    for suffix in ["one", "two"]:
        name = prefix + "-batch-" + suffix
        names.append(name); created.append(name)
        for backend in [["docker"], base]: call(backend, "create", "--name", name, "--stop-timeout", "0", "busybox:1.36", "true")
    for backend in [["docker"], base]:
        result = call(backend, "rm", active, created[0], prefix + "-missing", created[1], check=False)
        assert result.returncode != 0
        assert all(name.encode() in result.stdout for name in created), result
    assert inspect(active)["State"]["Running"]
    assert all(cli("inspect", name, check=False).returncode != 0 for name in created)

    # The server validates timeout state/range, independently of the CLI.
    bad = subprocess.run(["kubectl", "patch", "dockercontainer", active, "-n", namespace, "--type=merge", "-p",
                          '{"spec":{"stopGracePeriodSeconds":2}}'], capture_output=True, timeout=30)
    assert bad.returncode != 0 and b"only valid while desiredState is Stopped" in bad.stderr
    for invalid_seconds in [-1, 9223285637]:
        bad = subprocess.run(["kubectl", "patch", "dockercontainer", active, "-n", namespace, "--type=merge", "-p",
                              json.dumps({"spec": {"stopTimeoutSeconds": invalid_seconds}})], capture_output=True, timeout=30)
        assert bad.returncode != 0 and b"stopTimeoutSeconds" in bad.stderr
    for args in [["stop", "-t", "-1", active], ["restart", "--timeout", "-1", active],
                 ["create", "--stop-timeout", "-1", "busybox:1.36"]]:
        invalid = cli(*args, check=False)
        assert invalid.returncode != 0 and b"finite" in invalid.stderr
    assert inspect(active)["State"]["Running"]
    # Compose stop/restart use the same per-request timeout and reset rules.
    with tempfile.TemporaryDirectory(prefix="dockube-compose-timeout-") as work:
        project = prefix + "-compose"
        fixture = pathlib.Path(work, "compose.json")
        fixture.write_text(json.dumps({"services": {"task": {"image": "busybox:1.36", "expose": ["8080"],
            "command": ["sh", "-c", "trap '' TERM; echo trap-ready; while :; do sleep 1; done"]}}}))
        compose = ["compose", "-f", str(fixture), "-p", project]
        try:
            cli(*compose, "up", "-d")
            workload = project + "-task"
            ready(workload)
            cli(*compose, "stop", "--timeout", "1")
            assert inspect(workload)["Dockube"]["StopGracePeriodSeconds"] == 1
            cli(*compose, "start")
            ready(workload)
            previous_uid = inspect(workload)["Dockube"]["ExecutionID"]
            cli(*compose, "restart", "-t", "1")
            ready(workload)
            assert inspect(workload)["Dockube"]["ExecutionID"] != previous_uid
            assert inspect(workload)["Dockube"]["StopGracePeriodSeconds"] is None
        finally:
            cli(*compose, "down", check=False)
    print("configured/overridden stop grace, observed zero-grace behavior, reset on start, restart identity, rm guards/force/batch, Compose timeouts and server validation passed", flush=True)
finally:
    for name in names:
        cli("rm", "-f", name, check=False)
        call(["docker"], "rm", "-f", name, check=False)
