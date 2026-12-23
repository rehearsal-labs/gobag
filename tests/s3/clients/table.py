"""Turns the result files of all clients into one Markdown page.

    python3 table.py <folder with result files>
"""

import glob
import json
import os
import sys

import story

HOSTS = ("127.0.0.1", "localhost")
MARKS = {"passed": "✓", "not served yet": "501", "departs": "≠", "failed": "✗", "not applicable": "–"}
WIRE = {
    "request": "Request", "times": "Times", "digest": "x-amz-content-sha256", "content_encoding": "Content-Encoding",
    "length": "Length", "decoded_length": "x-amz-decoded-content-length", "chunk": "Largest chunk",
    "checksum": "Checksum", "signed_trailer": "Signed trailer", "expect": "Expect",
}


def row(cells):
    return "| " + " | ".join(str(cell).replace("|", "\\|").replace("\n", " ") for cell in cells) + " |"


def table(head, rows):
    return "\n".join([row(head), row(["---"] * len(head)), *map(row, rows), ""])


def main(folder):
    with open(os.path.join(os.path.dirname(os.path.abspath(__file__)), "clients.json")) as file:
        clients = json.load(file)
    results = {}
    for path in glob.glob(os.path.join(folder, "**", "*.json"), recursive=True):
        with open(path) as file:
            one = json.load(file)
        kind = "wire" if "wire" in one else one["host"]
        results.setdefault(one["client"], {})[kind] = one

    def at(client, host, step):
        steps = results.get(client, {}).get(host, {}).get("steps", [])
        return next((one for one in steps if one["step"] == step), None)

    def cell(client, step):
        first, second = at(client, "127.0.0.1", step), at(client, "localhost", step)
        if not first:
            return "?"
        mark = MARKS[first["status"]]
        same = not second or second["status"] == first["status"]
        return mark if same else f"{mark} (localhost: {MARKS[second['status']]})"

    shown = [name for name in clients if name in results] + [name for name in clients if name not in results]
    server = next((one["server"] for kinds in results.values() for one in kinds.values()), None)
    print(f"## S3 clients against {server or 'a server'}\n")
    print("✓ passed, ✗ failed, 501 the server does not serve this yet, ≠ the server is known to depart from AWS here, "
          "– not applicable, ? no result\n")
    print(table(["Step", *(clients[name]["name"] for name in shown)],
                [[step["name"], *(cell(name, step["name"]) for name in shown)] for step in story.STEPS]))

    failures = [(clients[name]["name"], host, one["step"], one["status"], f"`{one['detail'][:300]}`")
                for name in shown for host in HOSTS
                for one in results.get(name, {}).get(host, {}).get("steps", [])
                if one["status"] in ("failed", "departs", "not served yet")]
    if failures:
        print("### What did not pass\n")
        print(table(["Client", "Address", "Step", "Status", "Detail"], failures))

    print("### What each client sent for 20 MB\n")
    rows = []
    for name in shown:
        for one in results.get(name, {}).get("wire", {}).get("wire", []):
            rows.append([clients[name]["name"], one["operation"].replace("_", "-"), *(one[field] for field in WIRE)])
    print(table(["Client", "Step", *WIRE.values()], rows))

    print("### Presigned addresses\n")
    sent = [(clients[name]["name"], results[name]["wire"]) for name in shown if "wire" in results.get(name, {})]
    print(table(["Client", "GET", "PUT"],
                [[name, *(one["presigned"].get(method, "–") for method in ("GET", "PUT"))]
                 for name, one in sent if one["presigned"]]))

    print("### Where a bucket goes\n")
    print(table(["Client", *HOSTS],
                [[name, *(", ".join(one["hosts"][host]) for host in HOSTS)] for name, one in sent if one["hosts"]]))

    print("<details><summary>Versions, and why a step is not applicable</summary>\n")
    print(table(["Client", "Version"], [
        [clients[name]["name"], one["version"]] for name in shown if (one := results.get(name, {}).get("127.0.0.1"))]))
    print(table(["Client", "Step", "Reason"], [
        [client["name"], step, reason] for client in clients.values()
        for step, reason in client.get("not_applicable", {}).items()]))
    print("</details>")


main(sys.argv[1])
