package devconfig

import (
	"encoding/json"
	"fmt"
	"iter"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/stubbedev/laraveld/version"
)

const (
	// SchemaFile is where the generated schema is checked in, relative to
	// the repository root.
	SchemaFile = "schemas/laraveld.schema.json"
	// SchemaURL is where editors find the schema of laraveld.yaml, through
	// Modeline.
	SchemaURL = "https://raw.githubusercontent.com/stubbedev/laraveld/master/" + SchemaFile
	// Modeline is the first line of a laraveld.yaml that points
	// yaml-language-server, and the editors built on it, at SchemaURL.
	Modeline = "# yaml-language-server: $schema=" + SchemaURL

	schemaDraft       = "https://json-schema.org/draft/2020-12/schema"
	schemaKey         = "$schema"
	schemaIndent      = "  "
	formatCommand     = version.Name + "-command"
	formatDuration    = "go-duration"
	formatSeconds     = "go-duration-seconds"
	jsonTypeString    = "string"
	jsonTypeInteger   = "integer"
	jsonTypeArray     = "array"
	jsonTypeNull      = "null"
	jsonTag           = "json"
	minimumTag        = keywordMinimum
	keywordMinimum    = "minimum"
	keywordMaximum    = "maximum"
	keywordType       = "type"
	keywordEnum       = "enum"
	keywordMinItems   = "minItems"
	descriptionTag    = "jsonschema"
	commandMinItems   = 1
	schemaTitle       = FileName
	schemaDescription = "Optional per-project settings of laraveld; every key has a default."
)

type compiledSchema struct {
	root     *jsonschema.Schema
	group    *jsonschema.Schema
	resolved map[*jsonschema.Schema]*jsonschema.Resolved
	encoded  []byte
}

//nolint:gochecknoglobals // the schema is derived from the types once per process
var compiled = sync.OnceValues(compileSchema)

// SchemaJSON returns the JSON schema of laraveld.yaml, generated from Config.
func SchemaJSON() ([]byte, error) {
	schema, err := compiled()
	if err != nil {
		return nil, err
	}

	return slices.Clone(schema.encoded), nil
}

func compileSchema() (*compiledSchema, error) {
	types := leafSchemas()

	group, err := generate[Group](types, DefaultGroup())
	if err != nil {
		return nil, fmt.Errorf("generate queue group schema: %w", err)
	}

	types[reflect.TypeFor[Group]()] = group

	root, err := rootSchema(types)
	if err != nil {
		return nil, err
	}

	resolved := map[*jsonschema.Schema]*jsonschema.Resolved{}

	for _, tree := range []*jsonschema.Schema{root, group} {
		for node := range walkSchema(tree) {
			resolved[node], err = node.Resolve(nil)
			if err != nil {
				return nil, fmt.Errorf("resolve laraveld.yaml schema: %w", err)
			}
		}
	}

	encoded, err := json.MarshalIndent(root, "", schemaIndent)
	if err != nil {
		return nil, fmt.Errorf("encode laraveld.yaml schema: %w", err)
	}

	return &compiledSchema{root: root, group: group, resolved: resolved, encoded: append(encoded, '\n')}, nil
}

func rootSchema(types map[reflect.Type]*jsonschema.Schema) (*jsonschema.Schema, error) {
	root, err := generate[Config](types, Defaults())
	if err != nil {
		return nil, fmt.Errorf("generate laraveld.yaml schema: %w", err)
	}

	root.Schema = schemaDraft
	root.ID = SchemaURL
	root.Title = schemaTitle
	root.Description = schemaDescription
	schemaProperty := stringSchema()
	schemaProperty.Description = "The schema of this file."
	root.Properties[schemaKey] = schemaProperty
	root.PropertyOrder = slices.Insert(root.PropertyOrder, 0, schemaKey)

	return root, nil
}

func generate[T any](types map[reflect.Type]*jsonschema.Schema, defaults T) (*jsonschema.Schema, error) {
	schema, err := jsonschema.For[T](&jsonschema.ForOptions{IgnoreInvalidTypes: false, TypeSchemas: types})
	if err != nil {
		return nil, fmt.Errorf("infer: %w", err)
	}

	for node := range walkSchema(schema) {
		forbidNull(node)
	}

	err = applyMinimums(schema, reflect.TypeFor[T]())
	if err != nil {
		return nil, err
	}

	err = applyDefaults(schema, defaults)
	if err != nil {
		return nil, err
	}

	return schema, nil
}

func forbidNull(schema *jsonschema.Schema) {
	if !slices.Contains(schema.Types, jsonTypeNull) {
		return
	}

	schema.Types = slices.DeleteFunc(schema.Types, func(name string) bool { return name == jsonTypeNull })
	if len(schema.Types) == 1 {
		schema.Type, schema.Types = schema.Types[0], nil
	}
}

func applyMinimums(schema *jsonschema.Schema, fields reflect.Type) error {
	for _, field := range reflect.VisibleFields(fields) {
		property, found := schema.Properties[jsonName(field)]
		if !found {
			continue
		}

		if field.Type.Kind() == reflect.Struct {
			err := applyMinimums(property, field.Type)
			if err != nil {
				return err
			}
		}

		tag, tagged := field.Tag.Lookup(minimumTag)
		if !tagged {
			continue
		}

		minimum, err := strconv.ParseFloat(tag, 64)
		if err != nil {
			return fmt.Errorf("%s.%s: %s tag: %w", fields, field.Name, minimumTag, err)
		}

		property.Minimum = &minimum
	}

	return nil
}

func jsonName(field reflect.StructField) string {
	name, _, _ := strings.Cut(field.Tag.Get(jsonTag), ",")

	return name
}

func leafSchemas() map[reflect.Type]*jsonschema.Schema {
	duration := stringSchema()
	duration.Format = formatDuration

	seconds := stringSchema()
	seconds.Format = formatSeconds

	command := new(jsonschema.Schema)
	command.Types = []string{jsonTypeString, jsonTypeArray}
	command.Format = formatCommand
	command.Items = stringSchema()
	command.MinItems = new(commandMinItems)

	port := new(jsonschema.Schema)
	port.Type = jsonTypeInteger
	port.Minimum = new(float64(1))
	port.Maximum = new(float64(MaxPort))

	return map[reflect.Type]*jsonschema.Schema{
		reflect.TypeFor[Server]():   enumSchema(Servers()),
		reflect.TypeFor[OnChange](): enumSchema(OnChanges()),
		reflect.TypeFor[Duration](): duration,
		reflect.TypeFor[Seconds]():  seconds,
		reflect.TypeFor[Command]():  command,
		reflect.TypeFor[Port]():     port,
	}
}

func stringSchema() *jsonschema.Schema {
	schema := new(jsonschema.Schema)
	schema.Type = jsonTypeString

	return schema
}

func enumSchema[T ~string](values []T) *jsonschema.Schema {
	schema := stringSchema()

	schema.Enum = make([]any, len(values))
	for i, value := range values {
		schema.Enum[i] = string(value)
	}

	return schema
}

func stringFormats() map[string]func(string) error {
	return map[string]func(string) error{
		formatCommand: func(text string) error {
			_, err := ParseCommand(text)

			return err
		},
		formatDuration: func(text string) error {
			_, err := parseDuration(text)

			return err
		},
		formatSeconds: func(text string) error {
			_, err := parseSeconds(text)

			return err
		},
	}
}

func applyDefaults(schema *jsonschema.Schema, defaults any) error {
	value, err := jsonValue(defaults)
	if err != nil {
		return fmt.Errorf("defaults: %w", err)
	}

	return annotateDefaults(schema, value)
}

func jsonValue(typed any) (any, error) {
	raw, err := json.Marshal(typed)
	if err != nil {
		return nil, fmt.Errorf("encode %T: %w", typed, err)
	}

	var value any

	err = json.Unmarshal(raw, &value)
	if err != nil {
		return nil, fmt.Errorf("decode %T: %w", typed, err)
	}

	return value, nil
}

func annotateDefaults(schema *jsonschema.Schema, defaults any) error {
	object, ok := defaults.(map[string]any)
	if !ok {
		return nil
	}

	for name, property := range schema.Properties {
		value, found := object[name]
		if !found {
			continue
		}

		schema.Required = slices.DeleteFunc(schema.Required, func(r string) bool { return r == name })

		err := annotateDefault(property, value)
		if err != nil {
			return fmt.Errorf("default of %q: %w", name, err)
		}
	}

	return nil
}

func annotateDefault(property *jsonschema.Schema, value any) error {
	switch value.(type) {
	case nil:
		return nil
	case map[string]any:
		return annotateDefaults(property, value)
	default:
		raw, err := json.Marshal(value)
		if err != nil {
			return fmt.Errorf("encode %v: %w", value, err)
		}

		property.Default = raw

		return nil
	}
}

func walkSchema(root *jsonschema.Schema) iter.Seq[*jsonschema.Schema] {
	return func(yield func(*jsonschema.Schema) bool) {
		var visit func(*jsonschema.Schema) bool

		visit = func(node *jsonschema.Schema) bool {
			if node == nil {
				return true
			}

			if !yield(node) {
				return false
			}

			for _, property := range node.Properties {
				if !visit(property) {
					return false
				}
			}

			return visit(node.AdditionalProperties) && visit(node.Items)
		}

		visit(root)
	}
}
