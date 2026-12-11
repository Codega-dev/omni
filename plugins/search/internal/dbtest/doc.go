// Package dbtest gives tests a scratch Postgres database opened through the
// production db.Open, so migrations and the pgvector check run exactly as they
// do in the plugin.
//
// **invariant:** every database Open creates is named omni_search_test_<hex>
// and is dropped when the test ends; nothing else on the server is touched.
//
// The admin DSN is the local postgres superuser; it reads no environment.
// Tests skip, with the reason, when no Postgres answers or pgvector 0.8.0 or
// later is unavailable.
package dbtest
