package devconfig

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"

	"go.yaml.in/yaml/v3"
)

const (
	yamlTagMap   = "!!map"
	yamlTagSeq   = "!!seq"
	yamlTagStr   = "!!str"
	yamlTagNull  = "!!null"
	yamlTagBool  = "!!bool"
	yamlTagInt   = "!!int"
	yamlTagFloat = "!!float"
	mappingPair  = 2
)

var (
	errAnchor            = errors.New("anchors and aliases are not supported")
	errMultipleDocuments = errors.New("more than one YAML document; the file holds exactly one")
	errKeyNotString      = errors.New("mapping key is not a string")
	errDuplicateKey      = errors.New("duplicate key")
	errUnsupportedTag    = errors.New("unsupported YAML tag")
	errNotFinite         = errors.New("not a finite number")
)

type position struct {
	line   int
	column int
}

func positionOf(node *yaml.Node) position {
	return position{line: node.Line, column: node.Column}
}

type source struct {
	file      string
	positions map[string]position
}

func (s source) fail(pointer string, err error) *Error {
	return s.failAt(s.positions[pointer], pointer, err)
}

func (s source) failAt(at position, pointer string, err error) *Error {
	return &Error{File: s.file, Line: at.line, Column: at.column, Pointer: pointer, Err: err}
}

func parseYAML(file string, raw []byte) (any, source, error) {
	src := source{file: file, positions: map[string]position{}}
	decoder := yaml.NewDecoder(bytes.NewReader(raw))

	var doc yaml.Node

	err := decoder.Decode(&doc)
	if errors.Is(err, io.EOF) {
		return map[string]any{}, src, nil
	}

	if err != nil {
		return nil, src, src.failAt(position{line: 0, column: 0}, "", err)
	}

	var next yaml.Node

	err = decoder.Decode(&next)
	if err == nil {
		return nil, src, src.failAt(positionOf(&next), "", errMultipleDocuments)
	}

	if !errors.Is(err, io.EOF) {
		return nil, src, src.failAt(position{line: 0, column: 0}, "", err)
	}

	root := doc.Content[0]
	src.positions[""] = positionOf(root)

	value, err := src.convert(root, "")
	if err != nil {
		return nil, src, err
	}

	return value, src, nil
}

func (s source) convert(node *yaml.Node, pointer string) (any, error) {
	if node.Anchor != "" {
		return nil, s.failAt(positionOf(node), pointer, errAnchor)
	}

	switch node.Kind {
	case yaml.MappingNode:
		return s.mapping(node, pointer)
	case yaml.SequenceNode:
		return s.sequence(node, pointer)
	case yaml.ScalarNode:
		return s.scalar(node, pointer)
	case yaml.AliasNode:
		return nil, s.failAt(positionOf(node), pointer, errAnchor)
	case yaml.DocumentNode:
		return nil, s.failAt(positionOf(node), pointer, errMultipleDocuments)
	default:
		return nil, s.failAt(positionOf(node), pointer, unsupportedTag(node))
	}
}

func (s source) mapping(node *yaml.Node, pointer string) (any, error) {
	err := s.checkTag(node, pointer, yamlTagMap)
	if err != nil {
		return nil, err
	}

	object := make(map[string]any, len(node.Content)/mappingPair)

	for pair := range slices.Chunk(node.Content, mappingPair) {
		key, value := pair[0], pair[1]

		name, err := s.key(key, pointer)
		if err != nil {
			return nil, err
		}

		child := pointerChild(pointer, name)

		_, duplicate := object[name]
		if duplicate {
			return nil, s.failAt(positionOf(key), child, fmt.Errorf("%w %q", errDuplicateKey, name))
		}

		s.positions[child] = positionOf(key)

		object[name], err = s.convert(value, child)
		if err != nil {
			return nil, err
		}
	}

	return object, nil
}

func (s source) key(node *yaml.Node, pointer string) (string, error) {
	if node.Anchor != "" || node.Kind == yaml.AliasNode {
		return "", s.failAt(positionOf(node), pointer, errAnchor)
	}

	if node.Kind != yaml.ScalarNode || node.ShortTag() != yamlTagStr {
		return "", s.failAt(
			positionOf(node),
			pointer,
			fmt.Errorf("%w: %s %q", errKeyNotString, node.ShortTag(), node.Value),
		)
	}

	return node.Value, nil
}

func (s source) sequence(node *yaml.Node, pointer string) (any, error) {
	err := s.checkTag(node, pointer, yamlTagSeq)
	if err != nil {
		return nil, err
	}

	items := make([]any, len(node.Content))

	for index, item := range node.Content {
		child := pointerChild(pointer, strconv.Itoa(index))
		s.positions[child] = positionOf(item)

		items[index], err = s.convert(item, child)
		if err != nil {
			return nil, err
		}
	}

	return items, nil
}

func (s source) scalar(node *yaml.Node, pointer string) (any, error) {
	switch node.ShortTag() {
	case yamlTagStr:
		return node.Value, nil
	case yamlTagNull, yamlTagBool, yamlTagInt, yamlTagFloat:
		var value any

		err := node.Decode(&value)
		if err != nil {
			return nil, s.failAt(positionOf(node), pointer, err)
		}

		number, isFloat := value.(float64)
		if isFloat && (math.IsInf(number, 0) || math.IsNaN(number)) {
			return nil, s.failAt(positionOf(node), pointer, fmt.Errorf("%s: %w", node.Value, errNotFinite))
		}

		return value, nil
	default:
		return nil, s.failAt(positionOf(node), pointer, unsupportedTag(node))
	}
}

func (s source) checkTag(node *yaml.Node, pointer, want string) error {
	if node.ShortTag() == want {
		return nil
	}

	return s.failAt(positionOf(node), pointer, fmt.Errorf("%w %s", errUnsupportedTag, node.ShortTag()))
}

func unsupportedTag(node *yaml.Node) error {
	return fmt.Errorf("%w %s; quote the value to make it a string", errUnsupportedTag, node.ShortTag())
}
