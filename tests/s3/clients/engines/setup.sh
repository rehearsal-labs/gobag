set -e
python3 -m venv .venv
.venv/bin/pip install --quiet --require-hashes -r requirements.txt
.venv/bin/python -c 'import duckdb; duckdb.connect(config={"extension_directory": ".extensions"}).execute("INSTALL httpfs")'
