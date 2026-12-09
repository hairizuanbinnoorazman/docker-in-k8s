#!/usr/bin/env python3
"""Real Kubernetes stdin/attach and PTY tests; no runtime socket in workloads."""
import errno
import json
import fcntl
import os
import pty
import select
import signal
import struct
import subprocess
import termios
import tempfile
import time

binary = os.environ.get("DOCKUBE_BINARY", "./bin/dockube")
namespace = os.environ.get("DOCKUBE_NAMESPACE", "dockube-workloads")
base = [binary, "--namespace", namespace]
prefix = f"e2e-interactive-{os.getpid()}"
names = []
rbac_name = f"{prefix}-observer"
credentials = tempfile.TemporaryDirectory(prefix="dockube-attach-rbac-")


def cli(*args, **kwargs):
    return subprocess.run(base + list(args), timeout=90, check=True, **kwargs)


def wait_running(name):
    subprocess.run(["kubectl", "wait", "--for=jsonpath={.status.phase}=Running",
                    f"dockercontainer/{name}", "-n", namespace, "--timeout=90s"],
                   timeout=95, check=True, capture_output=True)


def new_name(suffix):
    name = f"{prefix}-{suffix}"
    names.append(name)
    return name


def restricted_environment():
    # Give the observer only logical-object reads, Pod reads and attach access.
    objects = [
        {"apiVersion": "v1", "kind": "ServiceAccount", "metadata": {"name": rbac_name, "namespace": namespace}},
        {"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "Role",
         "metadata": {"name": rbac_name, "namespace": namespace}, "rules": [
            {"apiGroups": ["dockube.io"], "resources": ["dockercontainers"], "verbs": ["get", "list"]},
            {"apiGroups": [""], "resources": ["pods"], "verbs": ["get"]},
            {"apiGroups": [""], "resources": ["pods/attach"], "verbs": ["create"]}]},
        {"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "RoleBinding",
         "metadata": {"name": rbac_name, "namespace": namespace},
         "subjects": [{"kind": "ServiceAccount", "name": rbac_name, "namespace": namespace}],
         "roleRef": {"apiGroup": "rbac.authorization.k8s.io", "kind": "Role", "name": rbac_name}}
    ]
    subprocess.run(["kubectl", "apply", "-f", "-"], input=json.dumps({"apiVersion": "v1", "kind": "List", "items": objects}),
                   text=True, capture_output=True, check=True, timeout=30)
    admin_config = json.loads(subprocess.run(["kubectl", "config", "view", "--raw", "--minify", "--flatten", "-o", "json"],
                                            capture_output=True, check=True, timeout=30).stdout)
    token = subprocess.run(["kubectl", "create", "token", rbac_name, "-n", namespace, "--duration=10m"],
                           capture_output=True, check=True, timeout=30).stdout.decode().strip()
    config = {"apiVersion": "v1", "kind": "Config", "clusters": admin_config["clusters"],
              "users": [{"name": "observer", "user": {"token": token}}],
              "contexts": [{"name": "observer", "context": {
                  "cluster": admin_config["clusters"][0]["name"], "user": "observer", "namespace": namespace}}],
              "current-context": "observer"}
    filename = os.path.join(credentials.name, "config")
    with open(filename, "x", opener=lambda path, flags: os.open(path, flags, 0o600)) as stream:
        json.dump(config, stream)
    return dict(os.environ, KUBECONFIG=filename)


class Terminal:
    def __init__(self, args):
        self.master, self.slave = pty.openpty()
        self.original = termios.tcgetattr(self.slave)
        self.resize(24, 80)
        self.process = subprocess.Popen(base + args, stdin=self.slave,
                                        stdout=self.slave, stderr=self.slave)
        self.output = b""

    def resize(self, rows, columns):
        fcntl.ioctl(self.slave, termios.TIOCSWINSZ, struct.pack("HHHH", rows, columns, 0, 0))

    def send(self, data):
        os.write(self.master, data)

    def until(self, marker, timeout=90):
        deadline = time.monotonic() + timeout
        while marker not in self.output:
            if time.monotonic() >= deadline:
                raise AssertionError(f"PTY did not produce {marker!r}: {self.output!r}")
            if select.select([self.master], [], [], 0.2)[0]:
                try:
                    data = os.read(self.master, 65536)
                except OSError as exc:
                    if exc.errno != errno.EIO:
                        raise
                    data = b""
                self.output += data
            elif self.process.poll() is not None:
                raise AssertionError(f"PTY exited {self.process.returncode}: {self.output!r}")
        return self.output

    def raw(self):
        deadline = time.monotonic() + 90
        while termios.tcgetattr(self.slave)[3] & termios.ICANON:
            assert self.process.poll() is None, "client exited before entering raw mode"
            assert time.monotonic() < deadline, "client did not enter raw mode"
            time.sleep(0.05)

    def finish(self, code):
        actual = self.process.wait(timeout=90)
        assert actual == code, (actual, code, self.output)
        assert termios.tcgetattr(self.slave) == self.original, "terminal state was not restored"

    def close(self):
        if self.process.poll() is None:
            self.process.terminate()
            try:
                self.process.wait(timeout=10)
            except subprocess.TimeoutExpired:
                self.process.kill()
                self.process.wait()
        os.close(self.master)
        os.close(self.slave)


terminals = []
try:
    # Docker and dockube both deliver piped input and EOF to the main process.
    payload = b"stdin-eof\nsecond-line\n"
    docker = subprocess.run(["docker", "run", "--rm", "-i", "busybox:1.36", "cat"],
                            input=payload, capture_output=True, check=True, timeout=90)
    name = new_name("pipe")
    result = cli("run", "-i", "--name", name, "busybox:1.36", "cat",
                 input=payload, capture_output=True)
    assert result.stdout == docker.stdout == payload, result
    assert result.stderr == b"", result.stderr

    # Invalid local -it input fails before a workload is created.
    invalid = f"{prefix}-invalid"
    result = subprocess.run(base + ["run", "-it", "--name", invalid, "busybox:1.36", "cat"],
                            input=b"", capture_output=True, timeout=30)
    assert result.returncode != 0 and b"not a terminal" in result.stderr, result
    absent = subprocess.run(["kubectl", "get", "dockercontainer", invalid, "-n", namespace],
                            capture_output=True, timeout=30)
    assert absent.returncode != 0 and b"NotFound" in absent.stderr, absent

    # Attach to the original detached process; keep stdout and stderr separate.
    name = new_name("attach")
    ident = cli("run", "-di", "--name", name, "busybox:1.36", "sh", "-c",
                'read value; printf "out:%s\\n" "$value"; printf "err:%s\\n" "$value" >&2; exit 9',
                capture_output=True).stdout.decode().strip()
    wait_running(name)
    result = subprocess.run(base + ["attach", ident[:6]], input=b"attached\n",
                            capture_output=True, timeout=90)
    assert result.returncode == 9, result
    assert result.stdout == b"out:attached\n", result.stdout
    assert result.stderr == b"err:attached\n", result.stderr

    # Foreground raw TTY, resize, detach, and reattach to the same process.
    name = new_name("tty")
    command = ('while read value; do case "$value" in size) stty size;; '
               'exit) exit 17;; *) printf "seen:%s\\n" "$value";; esac; done')
    session = Terminal(["run", "-it", "--name", name, "busybox:1.36", "sh", "-c", command])
    terminals.append(session)
    session.raw()
    session.send(b"hello\nsize\n")
    session.until(b"seen:hello")
    session.until(b"24 80")
    session.resize(40, 100)
    # Size polling is asynchronous; query again until the remote terminal updates.
    for _ in range(20):
        session.send(b"size\n")
        try:
            session.until(b"40 100", timeout=0.5)
            break
        except AssertionError:
            continue
    assert b"40 100" in session.output, session.output
    session.send(b"\x10\x11")
    session.finish(0)
    wait_running(name)
    reattached = Terminal(["attach", name])
    terminals.append(reattached)
    reattached.raw()
    reattached.send(b"again\n")
    reattached.until(b"seen:again")

    # Cancellation restores the terminal and leaves the TTY workload available.
    reattached.process.send_signal(signal.SIGTERM)
    reattached.finish(1)
    wait_running(name)

    # exec uses the same raw TTY setup and sends Ctrl-C through the remote PTY.
    execution = Terminal(["exec", "-it", name, "sh", "-c",
                          'trap "echo interrupt-handled; exit 42" INT; echo signal-ready; while :; do read value; done'])
    terminals.append(execution)
    execution.raw()
    execution.until(b"signal-ready")
    execution.send(b"\x03")
    execution.until(b"interrupt-handled")
    execution.finish(42)
    wait_running(name)

    # --no-stdin can connect to a TTY workload with redirected local stdin.
    restricted = restricted_environment()
    denied = subprocess.run(base + ["exec", name, "true"], env=restricted, capture_output=True, timeout=30)
    assert denied.returncode != 0 and b"forbidden" in denied.stderr, denied
    observer = subprocess.Popen(base + ["attach", "--no-stdin", name], env=restricted,
                                stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
    try:
        time.sleep(1)
        assert observer.poll() is None, "--no-stdin rejected redirected input"
        final = Terminal(["attach", name])
        terminals.append(final)
        final.raw()
        final.send(b"exit\n")
        final.finish(17)
        _, errors = observer.communicate(timeout=90)
        assert observer.returncode == 17 and not errors, (observer.returncode, errors)
    finally:
        if observer.poll() is None:
            observer.terminate()
            observer.communicate(timeout=10)
    print("interactive stdin/EOF, attach streams, TTY resize, detach/reattach, Ctrl-C, cancellation and restricted attach RBAC passed")
finally:
    for session in terminals:
        session.close()
    subprocess.run(["kubectl", "delete", "serviceaccount,role,rolebinding", rbac_name, "-n", namespace, "--ignore-not-found"],
                   capture_output=True, timeout=30)
    credentials.cleanup()
    for name in names:
        subprocess.run(base + ["rm", "-f", name], capture_output=True, timeout=45)
