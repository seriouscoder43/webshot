//go:build ignore

// The generator config is Go code so runtime and tooling need no extra YAML.
package main

import (
	"fmt"
	"os"

	"github.com/oapi-codegen/oapi-codegen/v2/pkg/codegen"
	"github.com/oapi-codegen/oapi-codegen/v2/pkg/util"
)

func main() {
	for _, spec := range []struct {
		path, pkg, out string
	}{
		{
			"../../schema/internal/capture.yaml",
			"capture",
			"../capture/types.gen.go",
		},
		{
			"../../schema/common/common.yaml",
			"common",
			"common/types.gen.go",
		},
		{
			"../../schema/public/webshot.yaml",
			"api",
			"types.gen.go",
		},
	} {
		doc, err := util.LoadSwagger(spec.path)
		if err != nil {
			panic(err)
		}

		// Generate data models for the handwritten handlers and protocol.
		// Keep shared models even if this document's own routes leave them unused.
		cfg := codegen.Configuration{
			PackageName: spec.pkg,
			Generate:    codegen.GenerateOptions{Models: true},
			OutputOptions: codegen.OutputOptions{
				SkipPrune: true,
				TypeMapping: &codegen.TypeMapping{
					String: codegen.FormatMapping{
						Formats: map[string]codegen.SimpleTypeSpec{
							"uuid": {
								Type:   "uuid.UUID",
								Import: "uuid",
							},
						},
					},
				},
			},
			ImportMapping: map[string]string{
				"../common/common.yaml": "github.com/seriouscoder43/webshot/internal/api/common",
			},
		}
		code, err := codegen.Generate(doc, cfg)
		if err != nil {
			panic(err)
		}

		if err = os.WriteFile(
			spec.out,
			[]byte(code),
			0644,
		); err != nil {
			panic(err)
		}

		fmt.Println(spec.out)
	}
}
