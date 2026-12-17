package watch

import (
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

const (
	rootRel       = "."
	suffixPattern = "*"
)

var (
	errNoInclude     = errors.New("watch: no include paths")
	errSuffixPattern = errors.New("a suffix pattern is " + suffixPattern + " followed by a file name ending")
	errEmptyPath     = errors.New("empty path")
	errAbsolutePath  = errors.New("must be relative to the root")
	errOutsideRoot   = errors.New("must name a path under the root")
)

type rules struct {
	include       []string
	excludePrefix []string
	excludeSuffix []string
}

func parseRules(include, exclude []string) (rules, error) {
	if len(include) == 0 {
		return rules{}, errNoInclude
	}

	parsed := rules{
		include:       make([]string, 0, len(include)),
		excludePrefix: make([]string, 0, len(exclude)),
		excludeSuffix: make([]string, 0, len(exclude)),
	}

	for _, name := range include {
		rel, err := parseRelative(name)
		if err != nil {
			return rules{}, fmt.Errorf("watch: include %q: %w", name, err)
		}

		parsed.include = append(parsed.include, rel)
	}

	for _, name := range exclude {
		if suffix, ok := strings.CutPrefix(name, suffixPattern); ok {
			if suffix == "" || strings.Contains(suffix, "/") {
				return rules{}, fmt.Errorf("watch: exclude %q: %w", name, errSuffixPattern)
			}

			parsed.excludeSuffix = append(parsed.excludeSuffix, suffix)

			continue
		}

		rel, err := parseRelative(name)
		if err != nil {
			return rules{}, fmt.Errorf("watch: exclude %q: %w", name, err)
		}

		parsed.excludePrefix = append(parsed.excludePrefix, rel)
	}

	return parsed, nil
}

func parseRelative(name string) (string, error) {
	switch {
	case name == "":
		return "", errEmptyPath
	case filepath.IsAbs(name):
		return "", errAbsolutePath
	case !filepath.IsLocal(name):
		return "", errOutsideRoot
	}

	rel := path.Clean(filepath.ToSlash(name))
	if rel == rootRel {
		return "", errOutsideRoot
	}

	return rel, nil
}

func within(rel, prefix string) bool {
	return rel == prefix || strings.HasPrefix(rel, prefix+"/")
}

func (r rules) included(rel string) bool {
	return slices.ContainsFunc(r.include, func(include string) bool { return within(rel, include) })
}

func (r rules) leadsToInclude(rel string) bool {
	if rel == rootRel {
		return true
	}

	for _, inc := range r.include {
		if strings.HasPrefix(inc, rel+"/") {
			return true
		}
	}

	return false
}

func (r rules) excluded(rel string) bool {
	for _, prefix := range r.excludePrefix {
		if within(rel, prefix) {
			return true
		}
	}

	for _, suffix := range r.excludeSuffix {
		if strings.HasSuffix(rel, suffix) {
			return true
		}
	}

	return false
}

func (r rules) reported(rel string) bool {
	return r.included(rel) && !r.excluded(rel)
}

func (r rules) watchedDir(rel string) bool {
	return !r.excluded(rel) && (r.included(rel) || r.leadsToInclude(rel))
}

// affected are the reported paths a change somewhere below rel may have
// touched: rel when it is reported, else the includes below it.
func (r rules) affected(rel string) []string {
	if r.reported(rel) {
		return []string{rel}
	}

	return slices.DeleteFunc(slices.Clone(r.include), func(include string) bool {
		return rel != rootRel && !within(include, rel) || r.excluded(include)
	})
}
