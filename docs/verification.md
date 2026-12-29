# Check a local build

From a checkout with Git and Go on macOS, run the checks below for the revision
you are evaluating. The final commands install the CLI and extract its companion
skill into a temporary directory.

```sh
test -z "$(gofmt -l .)"
go mod verify
go vet ./...
go test ./...
go test -race ./...
go build ./...
dest=$(mktemp -d)
GOBIN="$dest" go install ./cmd/koryphos
"$dest/koryphos" version
"$dest/koryphos" skill install "$dest/koryphos-skill"
```

Unit tests use fake cmux and harness executables. Temporary Git repositories exercise concurrent reservations, interrupted writes, stale checkouts and reviewed dependencies. No test needs an inference subscription. Run the live procedure only with authorized local sessions.
