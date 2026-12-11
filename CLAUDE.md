# omni

omni is a schema-driven GraphQL server: tables declared in a small DSL, served over Postgres with no hand-written resolvers. The server stays dumb; behaviour lives in plugins.

Read `docs/kb/index.md` first. It is the only source of rules.

## Gate

go build ./... && go vet ./... && go test -short ./...
