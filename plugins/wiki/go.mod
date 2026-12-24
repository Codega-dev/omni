module example.com/omni-plugin-wiki

go 1.26.0

replace example.com/omni => ../..

replace github.com/ricochet2200/glimmer => ../../../glimmer

// glimmer needs ariadne, which has no tag yet: it sits beside glimmer.
replace github.com/ricochet2200/ariadne => ../../../ariadne

require (
	example.com/omni v0.0.0-00010101000000-000000000000
	github.com/ricochet2200/glimmer v0.0.0
	github.com/yuin/goldmark v1.8.2
	go.yaml.in/yaml/v3 v3.0.5
)

require (
	github.com/coreos/go-oidc/v3 v3.18.0 // indirect
	github.com/go-jose/go-jose/v4 v4.1.4 // indirect
	github.com/go-text/typesetting v0.3.0 // indirect
	github.com/golang-jwt/jwt/v5 v5.3.1 // indirect
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	github.com/jackc/pgx/v5 v5.9.2 // indirect
	github.com/jackc/puddle/v2 v2.2.2 // indirect
	github.com/ricochet2200/ariadne v0.1.0 // indirect
	golang.org/x/image v0.31.0 // indirect
	golang.org/x/oauth2 v0.36.0 // indirect
	golang.org/x/sync v0.20.0 // indirect
	golang.org/x/text v0.37.0 // indirect
)
