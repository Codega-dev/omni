// Atlas environment config consumed by `atlas schema apply --env dev`,
// the step devops.Apply invokes after pipeline.Generate writes the HCL.
// Atlas reads the declarative HCL and diff-applies it against the live
// Postgres — existing rows survive a schema change.
//
// The dev environment is the only one this file declares; production
// schema changes flow through git → CI → RPM, not through atlas-on-the-
// running-server. If/when that changes, add a "prod" env block here.

env "dev" {
  // The declarative HCL produced by gen/migration; pipeline.Generate
  // writes this on every apply.
  src = "file://generated/atlas/schema.hcl"

  // The Postgres instance the running cmd/server connects to. Atlas
  // and the server reach it through the same container network: the
  // cmd/server container resolves "postgres" via Docker DNS; the host
  // (cmd/dev CLI path) reaches the same DB through the published
  // localhost:5433 port. Atlas also accepts the connection string from
  // the DATABASE_URL env var if it's set; we let it fall back to that.
  url = getenv("DATABASE_URL")

  // Atlas needs a "dev DB" to plan migrations against (it applies the
  // desired-state HCL there, introspects, and diffs against the live
  // DB). The `docker://` driver doesn't work from inside the migrator
  // container — there's no Docker daemon to talk to — so the dev
  // compose stack runs a second Postgres (service `postgres-atlas`)
  // dedicated to this. Its URL is injected via ATLAS_DEV_URL.
  dev = getenv("ATLAS_DEV_URL")
}
