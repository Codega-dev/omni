module example.com/omni-plugin-comms

go 1.25.0

replace example.com/omni => ../..

replace github.com/ricochet2200/glimmer => ../../../glimmer

require (
	example.com/omni v0.0.0-00010101000000-000000000000
	github.com/emersion/go-imap v1.2.1
	github.com/emersion/go-message v0.18.2
)

require (
	github.com/coreos/go-oidc/v3 v3.18.0 // indirect
	github.com/emersion/go-sasl v0.0.0-20200509203442-7bfe0ed36a21 // indirect
	github.com/go-jose/go-jose/v4 v4.1.4 // indirect
	github.com/golang-jwt/jwt/v5 v5.3.1 // indirect
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	github.com/jackc/pgx/v5 v5.9.2 // indirect
	github.com/jackc/puddle/v2 v2.2.2 // indirect
	golang.org/x/oauth2 v0.36.0 // indirect
	golang.org/x/sync v0.20.0 // indirect
	golang.org/x/text v0.37.0 // indirect
)
