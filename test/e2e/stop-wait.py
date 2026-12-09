#!/usr/bin/env python3
"""Compare stop exit codes and verify execution identity across start/restart."""
import json
import os
import subprocess
import time

base = [os.environ.get("DOCKUBE_BINARY", "./bin/dockube"), "--namespace", os.environ.get("DOCKUBE_NAMESPACE", "dockube-workloads")]
namespace = base[2]
prefix = f"e2e-stop-wait-{os.getpid()}"
names = []
docker_names = []
waiters = []


def run(*args, **kwargs):
    return subprocess.run(base + list(args), timeout=90, check=True, capture_output=True, **kwargs)


def obj(name):
    return json.loads(subprocess.run(["kubectl", "get", "dockercontainer", name, "-n", namespace, "-o", "json"],
                                     check=True, capture_output=True, timeout=30).stdout)


def running(name):
    subprocess.run(["kubectl", "wait", "--for=jsonpath={.status.phase}=Running", f"dockercontainer/{name}",
                    "-n", namespace, "--timeout=90s"], check=True, capture_output=True, timeout=95)
    # Only stop after the shell's TERM trap is installed.
    deadline = time.monotonic() + 30
    while b"trap-ready" not in run("logs", name).stdout:
        assert time.monotonic() < deadline, "trap not ready"
        time.sleep(0.2)


def waiter(name):
    process = subprocess.Popen(base + ["wait", name], stdout=subprocess.PIPE, stderr=subprocess.PIPE)
    waiters.append(process)
    time.sleep(0.6)
    assert process.poll() is None, "wait consumed a stale previous exit code"
    return process


def result(process, code):
    out, err = process.communicate(timeout=90)
    assert process.returncode == 0 and out == f"{code}\n".encode() and not err, (process.returncode, out, err)


try:
    for suffix, trap, expected in [("graceful", "exit 23", 23), ("forced", "", 137)]:
        name = f"{prefix}-{suffix}"
        names.append(name)
        docker_name = name + "-docker"
        docker_names.append(docker_name)
        script = f"trap '{trap}' TERM; echo trap-ready; while :; do sleep 1; done"
        subprocess.run(["docker", "run", "-d", "--name", docker_name, "busybox:1.36", "sh", "-c", script],
                       check=True, capture_output=True, timeout=60)
        run("run", "-d", "--name", name, "busybox:1.36", "sh", "-c", script)
        running(name)
        original_uid = obj(name)["status"]["executionID"]
        original_id = obj(name)["status"]["containerID"]
        before_stop = waiter(name)
        subprocess.run(["docker", "stop", docker_name], check=True, capture_output=True, timeout=60)
        docker_code = int(subprocess.run(["docker", "wait", docker_name], check=True, capture_output=True, timeout=30).stdout)
        assert docker_code == expected, (docker_code, expected)
        run("stop", name)
        result(before_stop, docker_code)
        assert int(run("wait", name).stdout) == docker_code
        status = obj(name)["status"]
        assert status["phase"] == "Stopped" and status["exitCode"] == docker_code, status
        assert status["lastTermination"]["executionID"] == original_uid, status
        pods = json.loads(subprocess.run(["kubectl", "get", "pods", "-n", namespace, "-l", f"dockube.io/container-name={name}", "-o", "json"],
                                         check=True, capture_output=True, timeout=30).stdout)
        assert not pods["items"], "stopped Pod or execution finalizer leaked"
        if suffix == "graceful":
            run("start", name)
            running(name)
            restarted = obj(name)["status"]
            assert restarted["executionID"] != original_uid and restarted["containerID"] == original_id, restarted
            assert "exitCode" not in restarted, restarted
            during_restart = waiter(name)
            run("restart", name)
            result(during_restart, 23)
            running(name)
            assert obj(name)["status"]["executionID"] != restarted["executionID"]
            after_restart = waiter(name)
            run("stop", name)
            result(after_restart, 23)
        print(f"stop/wait Docker parity passed: {suffix} exit {docker_code}", flush=True)

    # Start a naturally completed container without requiring stop first.
    name = f"{prefix}-completed"
    names.append(name)
    run("run", "-d", "--name", name, "busybox:1.36", "sh", "-c", "exit 7")
    assert int(run("wait", name).stdout) == 7
    before_start = obj(name)
    first_uid = before_start["status"]["executionID"]
    run("start", name)
    assert int(run("wait", name).stdout) == 7
    after_start = obj(name)
    assert after_start["status"]["executionID"] != first_uid, (before_start["status"], after_start["spec"], after_start["status"])
    run("stop", name)
    assert int(run("wait", name).stdout) == 7, "stop discarded natural exit status"

    # A process that never started has no exit code; do not invent one.
    name = f"{prefix}-pending"
    names.append(name)
    run("run", "-d", "--name", name, "invalid.invalid/dockube-missing:never")
    deadline = time.monotonic() + 30
    while not obj(name).get("status", {}).get("executionID"):
        assert time.monotonic() < deadline
        time.sleep(0.2)
    run("stop", name)
    unavailable = subprocess.run(base + ["wait", name], capture_output=True, timeout=30)
    assert unavailable.returncode != 0 and b"without a recorded exit code" in unavailable.stderr, unavailable
    assert "exitCode" not in obj(name)["status"]
    print("start/restart generation, stable identity, retained completion and missing-code checks passed", flush=True)
finally:
    for process in waiters:
        if process.poll() is None:
            process.terminate()
            process.communicate(timeout=10)
    for name in names:
        subprocess.run(base + ["rm", "-f", name], capture_output=True, timeout=45)
    for name in docker_names:
        subprocess.run(["docker", "rm", "-f", name], capture_output=True, timeout=30)
