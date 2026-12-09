#!/usr/bin/env python3
"""Create/inspect lifecycle and actual image-entrypoint parity on minikube."""
import json
import os
import pathlib
import subprocess
import tempfile
import time

namespace = os.environ.get("DOCKUBE_NAMESPACE", "dockube-workloads")
base = [os.environ.get("DOCKUBE_BINARY", "./bin/dockube"), "--namespace", namespace]
prefix = f"e2e-create-inspect-{os.getpid()}"
image = f"dockube-create-inspect:{os.getpid()}"
names = []
docker_names = []


def cli(*args):
    return subprocess.run(base + list(args), capture_output=True, check=True, timeout=90).stdout


def inspect(name):
    return json.loads(cli("inspect", name))[0]


def kget(kind, name):
    return json.loads(subprocess.check_output(["kubectl", "get", kind, name, "-n", namespace, "-o", "json"], timeout=30))


try:
    name = prefix + "-lifecycle"
    names.append(name)
    docker_name = name + "-docker"
    docker_names.append(docker_name)
    args = ["-e", "REQUESTED=value", "-w", "/tmp", "-p", "8080", "busybox:1.36", "sh", "-c", "echo created-started; sleep 300"]
    subprocess.run(["docker", "create", "--name", docker_name] + args, capture_output=True, check=True, timeout=90)
    ident = cli("create", "--name", name, *args).decode().strip()
    assert len(ident) == 12
    created = inspect(ident[:6])
    docker = json.loads(subprocess.check_output(["docker", "inspect", docker_name], timeout=30))[0]
    for field in ["Status", "Running", "ExitCode", "StartedAt", "FinishedAt"]:
        assert created["State"][field] == docker["State"][field], (field, created["State"], docker["State"])
    assert created["Config"]["Image"] == docker["Config"]["Image"]
    assert created["Config"]["Cmd"] == docker["Config"]["Cmd"]
    assert created["Config"]["WorkingDir"] == docker["Config"]["WorkingDir"]
    assert "REQUESTED=value" in created["Config"]["Env"]
    assert created["Dockube"]["Pod"] is None and not created["Dockube"]["HasExitCode"]
    subprocess.run(["kubectl", "wait", "--for=jsonpath={.status.phase}=Created", "dockercontainer/" + name,
                    "-n", namespace, "--timeout=30s"], check=True, capture_output=True, timeout=35)
    resources = json.loads(subprocess.check_output(["kubectl", "get", "pods,services", "-n", namespace,
                                                   "-l", f"dockube.io/container-name={name}", "-o", "json"], timeout=30))
    assert not resources["items"], "create allocated a Pod or Service"
    assert cli("wait", name) == b"0\n"
    assert cli("logs", "-f", name) == b""
    cli("stop", name)
    assert inspect(name)["State"]["Status"] == "created"
    assert name.encode() in cli("ps", "-a") and name.encode() not in cli("ps")
    duplicate = subprocess.run(base + ["create", "--name", name, "busybox:1.36"], capture_output=True, timeout=30)
    assert duplicate.returncode != 0 and b"already exists" in duplicate.stderr, duplicate

    cli("start", name)
    current = inspect(name)
    assert current["State"]["Running"] and current["Id"] == ident, current
    assert current["Dockube"]["Pod"]["UID"] == current["Dockube"]["ExecutionID"]
    assert current["State"]["StartedAt"] != "0001-01-01T00:00:00Z"
    assert cli("inspect", "-f", "{{.State.Status}}|{{.Config.Image}}|{{.State.Running}}", name) == b"running|busybox:1.36|true\n"
    assert cli("inspect", "--type", "container", "-f", "json", name).count(b"\n") == 1
    multiple = json.loads(cli("inspect", name, ident[:6]))
    assert [item["Id"] for item in multiple] == [ident, ident]
    invalid = subprocess.run(base + ["inspect", "-f", "{{.State.Pid}}", name], capture_output=True, timeout=30)
    assert invalid.returncode != 0 and not invalid.stdout
    cli("stop", name)
    stopped = inspect(name)
    assert stopped["State"]["Status"] == "exited" and stopped["Dockube"]["HasExitCode"], stopped
    assert stopped["State"]["ExitCode"] == int(cli("wait", name)) and stopped["Dockube"]["Pod"] is None

    # The API enforces Created as a first-execution state, not a reset operation.
    invalid = subprocess.run(["kubectl", "patch", "dockercontainer", name, "-n", namespace, "--type=merge",
                              "-p", '{"spec":{"desiredState":"Created"}}'], capture_output=True, timeout=30)
    assert invalid.returncode != 0 and b"cannot transition back to Created" in invalid.stderr, invalid

    # Local fixture with a nonempty image ENTRYPOINT and default CMD.
    with tempfile.TemporaryDirectory(prefix="dockube-entrypoint-") as work:
        pathlib.Path(work, "Dockerfile").write_text(
            'FROM busybox:1.36\nENTRYPOINT ' + json.dumps([
                "/bin/sh", "-c", 'printf \'entry:%s\\n\' "$1"', "sentinel"
            ]) + '\nCMD ["image-default"]\n')
        subprocess.run(["docker", "build", "-t", image, work], capture_output=True, check=True, timeout=90)
    subprocess.run(["minikube", "-p", os.environ.get("MINIKUBE_PROFILE", "dockube-ports"), "image", "load", image],
                   capture_output=True, check=True, timeout=90)
    for suffix, flags, arguments in [("default", [], []), ("argument", [], ["replacement"]),
                                      ("override", ["--entrypoint", "/bin/echo"], ["override"]),
                                      ("empty-cmd", ["--entrypoint", "/bin/echo"], [])]:
        name = prefix + "-" + suffix
        names.append(name)
        docker = subprocess.run(["docker", "run", "--rm"] + flags + [image] + arguments,
                                capture_output=True, check=True, timeout=60)
        actual = cli("run", "--name", name, *flags, image, *arguments)
        assert actual == docker.stdout, (suffix, actual, docker.stdout)
        if suffix == "default": assert actual == b"entry:image-default\n"
        if suffix == "argument": assert actual == b"entry:replacement\n"
    print("create/inspect lifecycle, templates, state transition validation and image ENTRYPOINT/CMD Docker parity passed", flush=True)
finally:
    for name in names:
        subprocess.run(base + ["rm", "-f", name], capture_output=True, timeout=45)
    for name in docker_names:
        subprocess.run(["docker", "rm", "-f", name], capture_output=True, timeout=30)
    subprocess.run(["docker", "image", "rm", image], capture_output=True, timeout=30)
