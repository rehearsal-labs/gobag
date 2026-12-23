"""Clients that read and write files in S3 for other tools: s3fs, PyArrow and DuckDB."""

import os
import sys
from importlib.metadata import version
from urllib.parse import urlsplit

import pyarrow
import pyarrow.parquet

from child import serve

ENGINE = sys.argv[1]


def numbers(rows):
    return pyarrow.table({"number": range(rows), "text": [f"row {row}" for row in range(rows)]})


class S3fs:
    def __init__(self):
        import s3fs
        self.files = s3fs.S3FileSystem()

    def write_table(self, bucket, key, rows):
        with self.files.open(f"{bucket}/{key}", "wb") as out:
            pyarrow.parquet.write_table(numbers(rows), out)

    def read_table(self, bucket, pattern):
        found = self.files.glob(f"{bucket}/{pattern}")
        tables = [pyarrow.parquet.read_table(name, columns=["number"], filesystem=self.files) for name in found]
        return {"sum": sum(pyarrow.compute.sum(table["number"]).as_py() for table in tables)}


class PyArrow(S3fs):
    def __init__(self):
        from pyarrow import fs
        # Without this PyArrow ignores AWS_ENDPOINT_URL_S3 and asks Amazon.
        self.files = fs.S3FileSystem(endpoint_override=os.environ["AWS_ENDPOINT_URL_S3"])
        self.selector = fs.FileSelector

    def write_table(self, bucket, key, rows):
        pyarrow.parquet.write_table(numbers(rows), f"{bucket}/{key}", filesystem=self.files)

    def read_table(self, bucket, pattern):
        folder, _, _ = pattern.rpartition("/")
        table = pyarrow.parquet.read_table(f"{bucket}/{folder}", columns=["number"], filesystem=self.files)
        return {"sum": pyarrow.compute.sum(table["number"]).as_py()}


class DuckDB:
    def __init__(self):
        import duckdb
        self.sql = duckdb.connect(config={"extension_directory": os.path.abspath(".extensions")}).execute
        self.sql("LOAD httpfs")
        # DuckDB reads no endpoint from the environment, and over http it needs to be told both.
        address = urlsplit(os.environ["AWS_ENDPOINT_URL_S3"])
        self.sql(f"""CREATE SECRET (TYPE s3, KEY_ID '{os.environ["AWS_ACCESS_KEY_ID"]}',
            SECRET '{os.environ["AWS_SECRET_ACCESS_KEY"]}', REGION '{os.environ["AWS_REGION"]}',
            ENDPOINT '{address.netloc}', USE_SSL false, URL_STYLE 'path')""")

    def write_table(self, bucket, key, rows):
        self.sql(f"""COPY (SELECT range AS number, 'row ' || range AS text FROM range({rows}))
            TO 's3://{bucket}/{key}' (FORMAT parquet)""")

    def read_table(self, bucket, pattern):
        return {"sum": int(self.sql(f"SELECT sum(number) FROM 's3://{bucket}/{pattern}'").fetchone()[0])}


engine = {"s3fs": S3fs, "pyarrow": PyArrow, "duckdb": DuckDB}[ENGINE]()
engine.version = lambda: {"version": f"{ENGINE} {version(ENGINE)}"}
serve(engine)
