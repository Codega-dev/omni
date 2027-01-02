module example.com/omni-plugin-search

go 1.27.0

replace example.com/omni => ../..

replace github.com/ricochet2200/glimmer => ../../../glimmer

replace github.com/Codega-dev/umap => ../../../umap
// glimmer needs ariadne, which has no tag yet: it sits beside glimmer.
replace github.com/ricochet2200/ariadne => ../../../ariadne

require (
	example.com/omni v0.0.0-00010101000000-000000000000
	github.com/Codega-dev/umap v0.0.0
	github.com/jackc/pgx/v5 v5.10.0
	github.com/ricochet2200/glimmer v0.0.0
	github.com/tmc/langchaingo v0.1.14
	github.com/yalue/onnxruntime_go v1.31.0
	gitlab.com/golang-commonmark/markdown v0.0.0-20211110145824-bf3e522c626a
)

require (
	github.com/coreos/go-oidc/v3 v3.18.0 // indirect
	github.com/dlclark/regexp2 v1.10.0 // indirect
	github.com/go-jose/go-jose/v4 v4.1.4 // indirect
	github.com/golang-jwt/jwt/v5 v5.3.1 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	github.com/jackc/puddle/v2 v2.2.2 // indirect
	github.com/pkoukk/tiktoken-go v0.1.6 // indirect
	gitlab.com/golang-commonmark/html v0.0.0-20191124015941-a22733972181 // indirect
	gitlab.com/golang-commonmark/linkify v0.0.0-20191026162114-a0c2df6c8f82 // indirect
	gitlab.com/golang-commonmark/mdurl v0.0.0-20191124015652-932350d1cb84 // indirect
	gitlab.com/golang-commonmark/puny v0.0.0-20191124015043-9f83538fa04f // indirect
	go.yaml.in/yaml/v3 v3.0.5 // indirect
	golang.org/x/oauth2 v0.36.0 // indirect
	golang.org/x/sync v0.24.0 // indirect
	golang.org/x/text v0.43.0 // indirect
)
