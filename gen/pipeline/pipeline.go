package pipeline

import (
	"sort"

	"example.com/omni/gen/bootstrap"
	"example.com/omni/gen/genfile"
	"example.com/omni/gen/ir"
	"example.com/omni/gen/migration"
)

// Generate runs the two generators and returns the combined file
// set, sorted by path:
//
//   - migration  — atlas HCL, the declarative record of the desired
//     schema (checked in; the parity tests diff the native migrator
//     against it, and CI rejects a tree that Generate would change)
//   - bootstrap  — generated/bootstrap, the `server bootstrap` seeder
func Generate(schema ir.Schema) ([]genfile.File, error) {
	var files []genfile.File

	files = append(files, migration.Generate(schema)...)

	bootstrapFiles, err := bootstrap.Generate(schema)
	if err != nil {
		return nil, err
	}
	files = append(files, bootstrapFiles...)

	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return files, nil
}
