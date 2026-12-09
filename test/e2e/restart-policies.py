#!/usr/bin/env python3
"""Docker comparison and real Kubernetes execution recovery. Uses current context."""
import json
import os
import pathlib
import subprocess
import tempfile
import time

namespace = os.environ.get("DOCKUBE_NAMESPACE", "dockube-workloads")
base = [os.environ.get("DOCKUBE_BINARY", "./bin/dockube"), "--namespace", namespace]
prefix = f"e2e-restarts-{os.getpid()}"
names = []


def call(backend, *args, check=True, timeout=120):
    result = subprocess.run(backend + list(args), capture_output=True, timeout=timeout)
    if check and result.returncode:
        raise AssertionError((backend, args, result.returncode, result.stdout.decode(), result.stderr.decode()))
    return result


def cli(*args, **kwargs):
    return call(base, *args, **kwargs)


def kube(*args):
    return call(["kubectl", "-n", namespace], *args)


def inspect(name, backend=base):
    return json.loads(call(backend, "inspect", name).stdout)[0]


def await_state(name, predicate, backend=base, seconds=100):
    deadline = time.monotonic() + seconds
    while time.monotonic() < deadline:
        state = inspect(name, backend)
        if predicate(state):
            return state
        time.sleep(0.25)
    raise AssertionError((name, "timed out", state))


def pair(suffix, policy, script, ports=False):
    name = prefix + "-" + suffix
    names.append(name)
    for backend in [["docker"], base]:
        args = ["run", "-d", "--name", name, "--restart", policy]
        if ports:
            args += ["-p", "8080"]
        call(backend, *args, "busybox:1.36", "sh", "-c", script)
    return name


try:
    name = pair("limited", "on-failure:2", "echo attempt; sleep 2; exit 7")
    for backend in [["docker"], base]:
        state = await_state(name, lambda s: s["State"]["Status"] == "exited" and s["RestartCount"] == 2, backend)
        assert state["State"]["ExitCode"] == 7, state
        assert state["HostConfig"]["RestartPolicy"] == {"Name": "on-failure", "MaximumRetryCount": 2}, state
    stable = inspect(name)
    time.sleep(5)
    assert inspect(name)["Dockube"]["ExecutionID"] == stable["Dockube"]["ExecutionID"]
    assert cli("wait", name).stdout.strip() == b"7"
    # An explicit start gets a fresh retry budget and new execution.
    cli("start", name)
    again = await_state(name, lambda s: s["State"]["Status"] == "exited" and s["RestartCount"] == 2
                        and s["Dockube"]["ExecutionID"] != stable["Dockube"]["ExecutionID"])
    assert again["Id"] == stable["Id"]
    print("PASS on-failure:2: three attempts, stable result, explicit start resets budget", flush=True)

    for suffix, policy, code in [("default", "no", 0), ("no-failure", "no", 7), ("success", "on-failure:2", 0)]:
        name = pair(suffix, policy, f"sleep 1; exit {code}")
        for backend in [["docker"], base]:
            state = await_state(name, lambda s: s["State"]["Status"] == "exited", backend)
            assert state["RestartCount"] == 0 and state["State"]["ExitCode"] == code, state
        # Deleting a completed Pod must not replay its side effects.
        state = inspect(name)
        kube("delete", "pod", state["Dockube"]["Pod"]["Name"], "--wait=true", "--timeout=35s")
        time.sleep(5)
        assert inspect(name)["Dockube"]["Pod"] is None
        assert cli("wait", name).stdout.strip() == str(code).encode()
    print("PASS default no replay after completed Pod deletion; on-failure ignores success", flush=True)

    for policy in ["always", "unless-stopped"]:
        name = pair(policy, policy, "sleep 2; exit 0", ports=True)
        first = await_state(name, lambda s: bool(s["Dockube"]["ExecutionID"]))
        service_name = name + "-publish"
        # Discover rather than assume service naming implementation.
        services = json.loads(kube("get", "service", "-l", "dockube.io/container-name=" + name, "-o", "json").stdout)["items"]
        assert len(services) == 1, services
        service_name = services[0]["metadata"]["name"]
        service_uid = services[0]["metadata"]["uid"]
        for backend in [["docker"], base]:
            await_state(name, lambda s: s["RestartCount"] >= 2, backend)
        assert inspect(name)["Dockube"]["ExecutionID"] != first["Dockube"]["ExecutionID"]
        service = json.loads(kube("get", "service", service_name, "-o", "json").stdout)
        assert service["metadata"]["uid"] == service_uid
        for backend in [["docker"], base]:
            call(backend, "stop", "-t", "1", name)
        frozen = inspect(name)
        time.sleep(5)
        assert inspect(name)["RestartCount"] == frozen["RestartCount"]
        assert inspect(name)["State"]["Status"] == "exited"
        cli("start", name)
        await_state(name, lambda s: s["RestartCount"] >= 1 and s["Dockube"]["ExecutionID"] != frozen["Dockube"]["ExecutionID"])
        cli("stop", "-t", "1", name)
    print("PASS always/unless-stopped: success retries, stable Service, stop cancels, start resumes", flush=True)

    name = prefix + "-foreground"
    names.append(name)
    for backend in [["docker"], base]:
        result = call(backend, "run", "--name", name, "--restart", "on-failure:1", "busybox:1.36", "sh", "-c", "echo foreground; sleep 2; exit 7", check=False)
        assert result.returncode == 7 and b"foreground" in result.stdout, (backend, result)
        await_state(name, lambda s: s["State"]["Status"] == "exited" and s["RestartCount"] == 1, backend)
    print("PASS foreground returns first process exit while retries continue", flush=True)

    # A real external deletion is an execution failure, not a logical manual stop.
    name = prefix + "-recovery"
    names.append(name)
    cli("run", "-d", "--name", name, "--restart", "always", "busybox:1.36", "sleep", "300")
    before = await_state(name, lambda s: s["State"]["Status"] == "running")
    kube("delete", "pod", before["Dockube"]["Pod"]["Name"], "--grace-period=1", "--wait=true", "--timeout=40s")
    recovered = await_state(name, lambda s: s["State"]["Status"] == "running"
                            and s["Dockube"]["ExecutionID"] != before["Dockube"]["ExecutionID"])
    assert recovered["Id"] == before["Id"] and recovered["RestartCount"] == 1
    cli("stop", "-t", "1", name)
    # Controller replacement must preserve explicit stop for both policies.
    call(["kubectl", "-n", "dockube-system"], "rollout", "restart", "deployment/dockube-controller")
    call(["kubectl", "-n", "dockube-system"], "rollout", "status", "deployment/dockube-controller", "--timeout=90s")
    time.sleep(4)
    assert inspect(name)["State"]["Status"] == "exited"
    for policy in ["always", "unless-stopped"]:
        assert inspect(prefix + "-" + policy)["State"]["Status"] == "exited"
    print("PASS external Pod loss recovers; controller replacement preserves manual stop", flush=True)

    with tempfile.TemporaryDirectory() as directory:
        project = prefix + "-compose"
        path = pathlib.Path(directory) / "compose.yaml"
        path.write_text(f"name: {project}\nservices:\n  worker:\n    image: busybox:1.36\n    command: [sh, -c, 'sleep 2; exit 9']\n    restart: 'on-failure:1'\n")
        names.append(project + "-worker")
        try:
            cli("compose", "-f", str(path), "up", "-d")
            state = await_state(project + "-worker", lambda s: s["RestartCount"] == 1 and s["State"]["Status"] == "exited")
            assert state["State"]["ExitCode"] == 9
        finally:
            cli("compose", "-f", str(path), "down", check=False)
    print("PASS Compose restart policy translation and execution", flush=True)
finally:
    for name in names:
        cli("rm", "-f", name, check=False)
        call(["docker"], "rm", "-f", name, check=False)
