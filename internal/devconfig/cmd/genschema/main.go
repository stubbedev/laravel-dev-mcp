// Command genschema writes the JSON schema of laraveld.yaml to
// devconfig.SchemaFile, relative to the working directory.
package main

import (
	"fmt"
	"os"

	"github.com/stubbedev/laraveld/internal/atomicfile"
	"github.com/stubbedev/laraveld/internal/devconfig"
)

const schemaPerm = 0o644

func main() {
	err := writeSchema(devconfig.SchemaFile)
	if err != nil {
		fmt.Fprintln(os.Stderr, "genschema:", err)
		os.Exit(1)
	}
}

func writeSchema(target string) error {
	schema, err := devconfig.SchemaJSON()
	if err != nil {
		return fmt.Errorf("generate the schema of %s: %w", devconfig.FileName, err)
	}

	err = atomicfile.Write(target, schema, schemaPerm)
	if err != nil {
		return fmt.Errorf("write the schema of %s: %w", devconfig.FileName, err)
	}

	return nil
}
