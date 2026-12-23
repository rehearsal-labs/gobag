"""Records what a client sends: a relay that passes the bytes on unchanged and keeps a copy of one direction."""

import re
import socket
import threading


class Relay:
    def __init__(self, port):
        self.target = port
        self.sent = []
        self.listener = socket.create_server(("127.0.0.1", 0), backlog=128)
        self.port = self.listener.getsockname()[1]
        threading.Thread(target=self.accept, daemon=True).start()

    def accept(self):
        while True:
            try:
                client, _ = self.listener.accept()
            except OSError:
                return
            server = socket.create_connection(("127.0.0.1", self.target))
            copy = bytearray()
            self.sent.append(copy)
            threading.Thread(target=self.pass_on, args=(client, server, copy), daemon=True).start()
            threading.Thread(target=self.pass_on, args=(server, client, None), daemon=True).start()

    @staticmethod
    def pass_on(source, target, copy):
        try:
            while data := source.recv(1 << 16):
                if copy is not None:
                    copy += data
                target.sendall(data)
            target.shutdown(socket.SHUT_WR)
        except OSError:
            source.close()
            target.close()

    def requests(self):
        return [request for sent in self.sent for request in parse(bytes(sent))]

    def close(self):
        self.listener.close()


def fields(lines):
    pairs = (line.split(":", 1) for line in lines if ":" in line)
    return {name.strip().lower(): value.strip() for name, value in pairs}


def chunks(data, at):
    """Sizes, joined bytes and trailers of a chunked body. HTTP and S3 use the same layout."""
    sizes, body = [], []
    while True:
        end = data.index(b"\r\n", at)
        size = int(data[at:end].split(b";")[0], 16)
        at = end + 2
        if size == 0:
            break
        sizes.append(size)
        body.append(data[at:at + size])
        at += size + 2
    end = at if data[at:at + 2] == b"\r\n" else data.find(b"\r\n\r\n", at)
    if end < 0:  # The last empty line is missing.
        end = len(data)
    trailers = fields(data[at:end].decode("latin-1").split("\r\n"))
    return sizes, b"".join(body), trailers, end + (2 if end == at else 4)


def parse(data):
    at = 0
    while (end := data.find(b"\r\n\r\n", at)) >= 0:
        line, *rest = data[at:end].decode("latin-1").split("\r\n")
        method, target, _ = line.split(" ", 2)
        headers = fields(rest)
        at = end + 4
        if headers.get("transfer-encoding", "").lower() == "chunked":
            _, body, _, at = chunks(data, at)
        else:
            size = int(headers.get("content-length", 0))
            body, at = data[at:at + size], at + size
        yield {"method": method, "target": target, "headers": headers, "body": body}


def shape(request):
    """The parts of one upload request that decide how a server must read it."""
    headers = request["headers"]
    digest = headers.get("x-amz-content-sha256", "none")
    if re.fullmatch("[0-9a-f]{64}", digest):
        digest = "SHA-256 of the body"
    sizes, trailers = [], {}
    if digest.startswith("STREAMING-"):
        sizes, _, trailers, _ = chunks(request["body"], 0)
    checksum = "x-amz-checksum-"
    checks = [name[len(checksum):] + " header" for name in headers if name.startswith(checksum) and name not in (
        "x-amz-checksum-algorithm", "x-amz-checksum-type")]
    checks += [name[len(checksum):] + " trailer" for name in trailers if name.startswith(checksum)]
    checks += ["content-md5 header"] if "content-md5" in headers else []
    return {
        "request": "UploadPart" if "partNumber=" in request["target"] else "PutObject",
        "digest": digest,
        "content_encoding": headers.get("content-encoding", "-"),
        "length": "chunked" if "transfer-encoding" in headers else "Content-Length",
        "decoded_length": "yes" if "x-amz-decoded-content-length" in headers else "-",
        "checksum": ", ".join(checks) or "-",
        "signed_trailer": "yes" if "x-amz-trailer-signature" in trailers else "-",
        "chunk": max(sizes) if sizes else "-",
        "expect": headers.get("expect", "-").lower(),
        "host": "path" if headers["host"].split(":")[0] in ("127.0.0.1", "localhost") else "bucket in the host name",
    }


def uploads(requests):
    """The different shapes among the uploads, each with how often it was sent."""
    found = []
    for request in requests:
        if request["method"] != "PUT" or not request["headers"].get("host"):
            continue
        if "x-amz-copy-source" in request["headers"] or not request["body"]:
            continue
        one = shape(request)
        for known in found:
            if {**known, "times": 0} == {**one, "times": 0}:
                known["times"] += 1
                break
        else:
            found.append({**one, "times": 1})
    return found
