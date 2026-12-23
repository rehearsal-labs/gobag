"""The child-process side of a client that is driven from Python: one JSON line in, one JSON line out."""

import json
import os
import subprocess
import sys


class Refused(Exception):
    """An S3 error as the client reports it. Either value may be unknown."""

    def __init__(self, code=None, status=None, message=""):
        super().__init__(message)
        self.answer = {"code": code, "status": status, "message": message}


def serve(client):
    """Each operation of the story is a method of the client with the same name."""
    for line in sys.stdin:
        values = json.loads(line)
        try:
            answer = {"ok": getattr(client, values.pop("op"))(**values) or {}}
        except Refused as refusal:
            answer = {"error": refusal.answer}
        except Exception as problem:  # noqa: BLE001 - reported to the runner, which names the step.
            answer = {"error": {"message": f"{type(problem).__name__}: {problem}"}}
        print(json.dumps(answer), flush=True)


def stream(path):
    """The file as a pipe: it has no length and cannot be rewound."""
    return subprocess.Popen(["cat", path], stdout=subprocess.PIPE).stdout


def contents(path):
    with open(path, "rb") as file:
        return file.read()


def files_in(folder):
    return [(name, os.path.join(folder, name)) for name in sorted(os.listdir(folder))]
