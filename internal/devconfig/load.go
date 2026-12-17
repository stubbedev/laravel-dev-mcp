package devconfig

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/stubbedev/laraveld/version"
)

const (
	// FileName is the project's committed configuration file.
	FileName = fileStem + fileExt

	fileStem = version.Name
	fileExt  = ".yaml"
	localEnv = "local"
)

var (
	// ErrInvalidEnv is an environment name that cannot name an overlay file.
	ErrInvalidEnv = errors.New("environment name must not contain a path separator")

	errUnknownKey   = errors.New("unknown key")
	errWrongType    = errors.New("wrong type")
	errBelowMinimum = errors.New("is less than the minimum")
	errAboveMaximum = errors.New("is more than the maximum")
	errUnknownValue = errors.New("unknown value")
	errTooFewItems  = errors.New("too few items")
	errMisnamed     = errors.New("misnamed configuration file")
)

// Error is a configuration file that is not valid laraveld.yaml.
type Error struct {
	// File is the path of the offending file; empty for a value not read
	// from one.
	File string
	// Line and Column locate Pointer in File, counting from 1; 0 when File
	// does not contain the offending value itself.
	Line   int
	Column int
	// Pointer is the JSON pointer of the offending value; empty for the
	// whole document.
	Pointer string
	// Err says what is wrong.
	Err error
}

// Error says which file, where in it, and what is wrong.
func (e *Error) Error() string {
	location := slices.DeleteFunc([]string{e.place(), e.Pointer}, func(part string) bool { return part == "" })

	return strings.Join(append(location, e.Err.Error()), ": ")
}

// Unwrap returns Err.
func (e *Error) Unwrap() error { return e.Err }

func (e *Error) place() string {
	if e.File == "" || e.Line == 0 {
		return e.File
	}

	return e.File + ":" + strconv.Itoa(e.Line) + ":" + strconv.Itoa(e.Column)
}

// Load reads laraveld.yaml from root, then laraveld.<envName>.yaml when
// envName is set, then laraveld.local.yaml, merging each over the previous
// one: objects merge key by key, arrays and scalars replace. It returns the
// result over Defaults and the files it read. Missing files are skipped;
// without any, Load returns Defaults. A .yml or .json file where a .yaml one
// would be read is an error naming the rename. Every queue group must be
// valid after each file, so an error names the file that made it invalid.
func Load(root, envName string) (Config, []string, error) {
	stems, err := fileStems(envName)
	if err != nil {
		return Config{}, nil, err
	}

	schema, err := compiled()
	if err != nil {
		return Config{}, nil, err
	}

	var (
		merged any
		read   []string
	)

	cfg := Defaults()

	for _, stem := range stems {
		err = refuseMisnamed(root, stem)
		if err != nil {
			return Config{}, nil, err
		}

		path := filepath.Join(root, stem+fileExt)

		doc, src, readErr := readFile(schema, path)
		if errors.Is(readErr, fs.ErrNotExist) {
			continue
		}

		if readErr != nil {
			return Config{}, nil, readErr
		}

		merged = merge(merged, doc)

		read = append(read, path)

		cfg, err = decode(merged)
		if err != nil {
			return Config{}, nil, fmt.Errorf("decode %s: %w", strings.Join(read, ", "), err)
		}

		err = validateGroups(cfg.Queue.Groups, src)
		if err != nil {
			return Config{}, nil, err
		}

		err = cfg.check(src)
		if err != nil {
			return Config{}, nil, err
		}
	}

	return cfg, read, nil
}

func validateGroups(groups map[string]Group, src source) error {
	for _, name := range slices.Sorted(maps.Keys(groups)) {
		err := groups[name].Validate()

		groupErr, invalid := errors.AsType[*Error](err)
		if invalid {
			return src.fail(pointerChild(groupsPointer, name)+groupErr.Pointer, groupErr.Err)
		}

		if err != nil {
			return fmt.Errorf("queue group %q: %w", name, err)
		}
	}

	return nil
}

func misnamedExts() []string {
	return []string{".yml", ".json"}
}

func refuseMisnamed(root, stem string) error {
	for _, ext := range misnamedExts() {
		path := filepath.Join(root, stem+ext)

		_, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}

		if err != nil {
			return fmt.Errorf("look for a misnamed configuration file: %w", err)
		}

		return &Error{
			File:    path,
			Line:    0,
			Column:  0,
			Pointer: "",
			Err:     fmt.Errorf("%w: rename it to %s", errMisnamed, stem+fileExt),
		}
	}

	return nil
}

func fileStems(envName string) ([]string, error) {
	local := envFileStem(localEnv)

	if envName == "" || envName == localEnv {
		return []string{fileStem, local}, nil
	}

	err := CheckEnvName(envName)
	if err != nil {
		return nil, err
	}

	return []string{fileStem, envFileStem(envName), local}, nil
}

// CheckEnvName returns an error wrapping ErrInvalidEnv unless envName is empty
// or can name the overlay files of an environment.
func CheckEnvName(envName string) error {
	if envName != "" && filepath.Base(envName) != envName {
		return fmt.Errorf("%w: %q", ErrInvalidEnv, envName)
	}

	return nil
}

func envFileStem(envName string) string {
	return fileStem + "." + envName
}

func readFile(schema *compiledSchema, path string) (any, source, error) {
	raw, err := os.ReadFile(path) //nolint:gosec // G304: reading the project's own config file is the point
	if err != nil {
		return nil, source{}, fmt.Errorf("read %s: %w", path, err)
	}

	doc, src, err := parseYAML(path, raw)
	if err != nil {
		return nil, source{}, err
	}

	err = newValidation(schema, src).check(schema.root, doc, "")
	if err != nil {
		return nil, source{}, err
	}

	return doc, src, nil
}

func merge(base, over any) any {
	baseObject, baseOK := base.(map[string]any)
	overObject, overOK := over.(map[string]any)

	if !baseOK || !overOK {
		return over
	}

	merged := maps.Clone(baseObject)
	for key, value := range overObject {
		merged[key] = merge(baseObject[key], value)
	}

	return merged
}

func decode(merged any) (Config, error) {
	cfg := Defaults()

	raw, err := json.Marshal(merged)
	if err != nil {
		return Config{}, fmt.Errorf("encode merged configuration: %w", err)
	}

	err = json.Unmarshal(raw, &cfg)
	if err != nil {
		return Config{}, fmt.Errorf("decode merged configuration: %w", err)
	}

	return cfg, nil
}

type validation struct {
	schema  *compiledSchema
	formats map[string]func(string) error
	src     source
}

func newValidation(schema *compiledSchema, src source) validation {
	return validation{schema: schema, formats: stringFormats(), src: src}
}

func (v validation) check(schema *jsonschema.Schema, value any, pointer string) error {
	if schema == nil {
		return nil
	}

	err := v.checkChildren(schema, value, pointer)
	if err != nil {
		return err
	}

	err = v.checkFormat(schema, value)
	if err != nil {
		return v.fail(pointer, err)
	}

	err = v.schema.resolved[schema].Validate(value)
	if err != nil {
		return v.fail(pointer, reword(schema, value, innermost(err)))
	}

	return nil
}

func reword(schema *jsonschema.Schema, value any, err error) error {
	keyword, _, _ := strings.Cut(err.Error(), ":")

	switch keyword {
	case keywordType:
		return fmt.Errorf("%w: got %s, want %s", errWrongType, describeValue(value), wantedTypes(schema))
	case keywordMinimum:
		return fmt.Errorf("%v %w %s", value, errBelowMinimum, strconv.FormatFloat(*schema.Minimum, 'f', -1, 64))
	case keywordMaximum:
		return fmt.Errorf("%v %w %s", value, errAboveMaximum, strconv.FormatFloat(*schema.Maximum, 'f', -1, 64))
	case keywordEnum:
		return fmt.Errorf("%w %q; valid values: %s", errUnknownValue, value, enumValues(schema))
	case keywordMinItems:
		return fmt.Errorf(
			"%w: got %d, want at least %d",
			errTooFewItems,
			reflect.ValueOf(value).Len(),
			*schema.MinItems,
		)
	default:
		return err
	}
}

func describeValue(value any) string {
	switch typed := value.(type) {
	case nil:
		return jsonTypeNull
	case string:
		return "the string " + strconv.Quote(typed)
	case map[string]any:
		return "an object"
	case []any:
		return "an array"
	default:
		return fmt.Sprint(typed)
	}
}

func enumValues(schema *jsonschema.Schema) string {
	values := make([]string, len(schema.Enum))
	for i, value := range schema.Enum {
		values[i] = fmt.Sprint(value)
	}

	return strings.Join(values, ", ")
}

func wantedTypes(schema *jsonschema.Schema) string {
	types := schema.Types
	if schema.Type != "" {
		types = []string{schema.Type}
	}

	quoted := make([]string, len(types))
	for i, name := range types {
		quoted[i] = strconv.Quote(name)
	}

	return strings.Join(quoted, " or ")
}

func (v validation) checkFormat(schema *jsonschema.Schema, value any) error {
	text, isString := value.(string)
	format, hasFormat := v.formats[schema.Format]

	if !isString || !hasFormat {
		return nil
	}

	return format(text)
}

func (v validation) checkChildren(schema *jsonschema.Schema, value any, pointer string) error {
	switch typed := value.(type) {
	case map[string]any:
		for _, key := range slices.Sorted(maps.Keys(typed)) {
			child := pointerChild(pointer, key)

			property, err := propertySchema(schema, key)
			if err != nil {
				return v.fail(child, err)
			}

			err = v.check(property, typed[key], child)
			if err != nil {
				return err
			}
		}
	case []any:
		for index, item := range typed {
			err := v.check(schema.Items, item, pointerChild(pointer, strconv.Itoa(index)))
			if err != nil {
				return err
			}
		}
	default:
	}

	return nil
}

func pointerChild(parent, token string) string {
	return parent + "/" + strings.NewReplacer("~", "~0", "/", "~1").Replace(token)
}

func propertySchema(schema *jsonschema.Schema, key string) (*jsonschema.Schema, error) {
	property, ok := schema.Properties[key]
	if ok {
		return property, nil
	}

	if schema.Properties != nil {
		valid := strings.Join(slices.Sorted(maps.Keys(schema.Properties)), ", ")

		return nil, fmt.Errorf("%w %q; valid keys: %s", errUnknownKey, key, valid)
	}

	return schema.AdditionalProperties, nil
}

func (v validation) fail(pointer string, err error) error {
	return v.src.fail(pointer, err)
}

func innermost(err error) error {
	for {
		inner := errors.Unwrap(err)
		if inner == nil {
			return err
		}

		err = inner
	}
}
