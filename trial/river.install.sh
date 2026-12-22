set -euo pipefail
go version
# Compiles the tests that make test will run, without running them.
make -n test TEST_DATABASE=postgres | sed -n 's|^\(cd /.*\) && go test.*|(\1 \&\& go test -exec true ./...)|p' | bash > /dev/null
