"""Plays the story with one S3 client against the server that the environment names.

    gobag run -- python3 tests/s3/clients/run.py boto3

It reads AWS_ENDPOINT_URL_S3, AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY and AWS_REGION and hands them to the
client, which gets no other settings except those named under "settings" in clients.json.
"""

import argparse
import contextlib
import datetime
import hashlib
import hmac
import http.client
import json
import os
import re
import shlex
import subprocess
import sys
import tempfile
import threading
import time
import urllib.parse

import story
import wire

HERE = os.path.dirname(os.path.abspath(__file__))
NOT_SERVED = re.compile(r"NotImplemented|\b501\b|Gobag refused this request")  # As the clients tell of a 501.
WAIT = 90  # Seconds an operation may take. A lost "100 Continue" or a bad framing often shows as a hang.


class Client:
    """One client as a child process: it reads an operation per line and answers each with a line of JSON."""

    class Refused(Exception):
        def __init__(self, code, status, message):
            super().__init__(f"{code or 'no code'} (status {status}): {message}")
            self.code, self.status = code, status

    class Broken(Exception):
        """The client itself failed, not the server."""

    def __init__(self, settings, environment, folder):
        self.settings, self.environment, self.folder = settings, environment, folder
        self.process = None

    def start(self):
        self.log = open(os.path.join(self.folder, "client.log"), "ab+")
        self.process = subprocess.Popen(
            shlex.split(self.settings["run"]), cwd=os.path.join(HERE, self.settings["folder"]), env=self.environment,
            stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=self.log)

    def call(self, operation, **values):
        if not self.process:
            self.start()
        timer = threading.Timer(WAIT, self.process.kill)
        timer.start()
        try:
            self.process.stdin.write(json.dumps({"op": operation, **values}).encode() + b"\n")
            self.process.stdin.flush()
            line = self.process.stdout.readline()
        except BrokenPipeError:
            line = b""
        finally:
            timed_out = not timer.is_alive()
            timer.cancel()
        if not line:
            self.stop()
            reason = f"no answer within {WAIT} s" if timed_out else f"the client stopped: {self.last_words()}"
            raise self.Broken(f"{operation}: {reason}")
        answer = json.loads(line)
        if "error" in answer:
            error = answer["error"]
            if not error.get("code") and not error.get("status"):
                raise self.Broken(f"{operation}: {error.get('message')}")
            raise self.Refused(error.get("code"), error.get("status"), error.get("message"))
        return answer["ok"]

    def last_words(self):
        self.log.seek(0)
        return self.log.read()[-1500:].decode(errors="replace").strip()

    def stop(self):
        if self.process:
            self.process.kill()
            self.process.wait()
            self.process = None

    @contextlib.contextmanager
    def in_region(self, region, told):
        # boto3 reads only the second name.
        environment = {**self.environment, "AWS_REGION": region, "AWS_DEFAULT_REGION": region}
        other = Client(self.settings, environment, self.folder)
        try:
            yield story.Story.with_client(told, other)
        finally:
            other.stop()


def plain_request(environment):
    """Signed requests without a client. Path-style, no body, Signature Version 4."""
    port = urllib.parse.urlsplit(environment["AWS_ENDPOINT_URL_S3"]).port
    access, secret = environment["AWS_ACCESS_KEY_ID"], environment["AWS_SECRET_ACCESS_KEY"]
    region = environment["AWS_REGION"]

    def send(method, bucket, key=""):
        path = urllib.parse.quote(f"/{bucket}/{key}" if key else f"/{bucket}", safe="/-_.~")
        moment = datetime.datetime.now(datetime.timezone.utc).strftime("%Y%m%dT%H%M%SZ")
        empty = hashlib.sha256(b"").hexdigest()
        signed = {"host": f"127.0.0.1:{port}", "x-amz-content-sha256": empty, "x-amz-date": moment}
        names = ";".join(signed)
        lines = "".join(f"{name}:{value}\n" for name, value in signed.items())
        request = f"{method}\n{path}\n\n{lines}\n{names}\n{empty}"
        scope = f"{moment[:8]}/{region}/s3/aws4_request"
        text = f"AWS4-HMAC-SHA256\n{moment}\n{scope}\n{hashlib.sha256(request.encode()).hexdigest()}"
        key_bytes = f"AWS4{secret}".encode()
        for part in (*scope.split("/"), text):
            key_bytes = hmac.new(key_bytes, part.encode(), hashlib.sha256).digest()
        signed["authorization"] = (f"AWS4-HMAC-SHA256 Credential={access}/{scope}, "
                                   f"SignedHeaders={names}, Signature={key_bytes.hex()}")
        connection = http.client.HTTPConnection("127.0.0.1", port, timeout=30)
        connection.request(method, path, headers=signed)
        answer = connection.getresponse()
        body = answer.read()
        connection.close()
        return answer.status, {name.lower(): value for name, value in answer.getheaders()}, body

    return send


def child_environment(settings, endpoint, home):
    """The caller's environment without its own AWS settings and files, plus what Gobag hands to a command."""
    kept = {name: value for name, value in os.environ.items() if not name.startswith(("AWS_", "MC_", "RCLONE_"))}
    given = {name: os.environ[name] for name in ("AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_REGION")}
    values = {**kept, **given, "AWS_ENDPOINT_URL_S3": endpoint, "HOME": home, "PYTHONPATH": HERE}
    values.update(AWS_CONFIG_FILE=os.devnull, AWS_SHARED_CREDENTIALS_FILE=os.devnull)
    for name, value in settings.get("settings", {}).items():
        values[name] = value.format(**values)
    return values


def play(settings, endpoint, level, only, folder, departures):
    environment = child_environment(settings, endpoint, folder)
    client = Client(settings, environment, folder)
    prefix = f"story-{os.getpid()}-{int(time.time()) % 100_000}"
    results = []
    try:
        version = client.call("version")["version"]
        told = story.Story(client, plain_request(environment), folder, prefix)
        for step in story.STEPS:
            if only and step["name"] not in only or level == "objects" and step["level"] != "objects":
                continue
            result = {"step": step["name"], "level": step["level"], "status": "passed", "detail": ""}
            reason = settings.get("not_applicable", {}).get(step["name"])
            if step["only"] and step["only"] != settings.get("kind"):
                reason = f"not a {step['only']}"
            if step["name"] not in settings.get("plays", [step["name"]]):
                reason = f"played only by clients that are not a {settings['kind']}"
            started = time.monotonic()
            if reason:
                result.update(status="not applicable", detail=reason)
            else:
                try:
                    step["play"](told)
                except Exception as problem:  # noqa: BLE001 - any failure belongs in the table, not in a crash.
                    kind = "" if isinstance(problem, (story.Mismatch, Client.Broken)) else f"{type(problem).__name__} "
                    known, status = departures.get(step["name"]), "failed"
                    if step["needs"] and NOT_SERVED.search(str(problem)):
                        status = "not served yet"
                    elif known and settings["id"] in known.get("clients", [settings["id"]]):
                        status = "departs"
                    result.update(status=status, detail=f"{kind}{problem}")
            result["seconds"] = round(time.monotonic() - started, 2)
            results.append(result)
            print(f"{result['status']:15}{step['name']:24}{result['seconds']:6.2f} s  {result['detail'][:400]}", flush=True)
    finally:
        client.stop()
    return {"version": version, "steps": results}


def record(settings, endpoint, folder):
    """What the client sends for the two 20 MB uploads, where it sends it under both addresses, and what its presigned
    addresses carry."""
    server = plain_request({**os.environ, "AWS_ENDPOINT_URL_S3": endpoint})
    found, hosts, presigned, skipped = [], {}, {}, settings.get("not_applicable", {})
    port = urllib.parse.urlsplit(endpoint).port

    def send(operation, host):
        with contextlib.closing(wire.Relay(port)) as relay:
            client = Client(settings, child_environment(settings, f"http://{host}:{relay.port}", folder), folder)
            told = story.Story(client, server, folder, f"wire-{os.getpid()}-{operation[4:]}-{host.replace('.', '-')}")
            values = {"bucket": told.bucket, "key": "wire", "file": told.file(told.random(story.LARGE))}
            try:
                client.call(operation, **values)
            except (Client.Refused, Client.Broken) as problem:
                print(f"{operation} at {host} failed: {problem}")
            try:
                if operation == "put_file" and host == "127.0.0.1":
                    for method in ("GET", "PUT"):
                        if f"presigned-{method.lower()}" not in skipped:
                            presigned[method] = described(
                                client.call("presign", method=method, bucket=told.bucket, key="wire", expires=60)["url"])
            finally:
                client.stop()
            return wire.uploads(relay.requests())

    if "plays" not in settings:
        for operation in ("put_file", "put_stream"):
            if operation.replace("_", "-") not in skipped:
                found += [{"operation": operation, **one} for one in send(operation, "127.0.0.1")]
        first = "put_file" if "put-file" not in skipped else "put_stream"
        hosts = {"127.0.0.1": sorted({one["host"] for one in found}),
                 "localhost": sorted({one["host"] for one in send(first, "localhost")})}
    return {"wire": found, "hosts": hosts, "presigned": presigned}


def described(signed):
    """A presigned address without what differs from call to call."""
    shown = ("X-Amz-Content-Sha256", "X-Amz-SignedHeaders", "x-amz-checksum-crc32", "x-amz-checksum-mode",
             "x-amz-sdk-checksum-algorithm", "x-id")
    address = urllib.parse.urlsplit(signed)
    names = [f"{name}={value}" if name in shown else name for name, value in urllib.parse.parse_qsl(address.query)]
    return f"{address.scheme}: " + ", ".join(names)


def main():
    with open(os.path.join(HERE, "clients.json")) as file:
        clients = json.load(file)
    with open(os.path.join(HERE, "departures.json")) as file:
        servers = json.load(file)
    options = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    options.add_argument("client", choices=clients)
    options.add_argument("--level", choices=["objects", "application"], default="application")
    options.add_argument("--localhost", action="store_true", help="use http://localhost instead of http://127.0.0.1")
    options.add_argument("--step", action="append", help="play only this step; may be repeated")
    options.add_argument("--server", choices=servers, help="do not fail where this server is known to depart from AWS")
    options.add_argument("--setup", action="store_true", help="only fetch and build the client")
    options.add_argument("--wire", action="store_true", help="record what the client sends instead of playing the story")
    options.add_argument("--out", help="write the results to this JSON file")
    options = options.parse_args()

    settings = {"id": options.client, "folder": options.client, **clients[options.client]}
    if options.setup:
        sys.exit(subprocess.run(settings["setup"], shell=True, cwd=os.path.join(HERE, settings["folder"])).returncode)
    host = "localhost" if options.localhost else "127.0.0.1"
    endpoint = f"http://{host}:{urllib.parse.urlsplit(os.environ['AWS_ENDPOINT_URL_S3']).port}"
    with tempfile.TemporaryDirectory() as folder:
        if options.wire:
            result = record(settings, endpoint, folder)
            print(json.dumps(result, indent=1))
        else:
            result = play(settings, endpoint, options.level, options.step, folder, servers.get(options.server, {}))
            print(f"\n{result['version']} at {host}: " + ", ".join(
                f"{sum(one['status'] == status for one in result['steps'])} {status}"
                for status in ("passed", "failed", "not served yet", "departs", "not applicable")))
    if options.out:
        with open(options.out, "w") as file:
            json.dump({"client": options.client, "server": options.server, "host": host, **result}, file, indent=1)
    if any(one["status"] == "failed" for one in result.get("steps", [])):
        sys.exit(1)


if __name__ == "__main__":
    main()
