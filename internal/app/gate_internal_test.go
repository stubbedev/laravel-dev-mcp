package app

import (
	"strings"
	"testing"
)

func TestParseToolsLoadsFullSet(t *testing.T) {
	t.Parallel()

	reg, err := loadTools()
	if err != nil {
		t.Fatalf("load the embedded tools: %v", err)
	}

	if len(reg.tools) < 10 {
		t.Fatalf("expected the full toolset loaded, got %d", len(reg.tools))
	}

	for _, def := range reg.tools {
		if reg.validators[def.Name] == nil {
			t.Fatalf("validator missing for %q", def.Name)
		}

		if reg.handlers[def.Name] == nil {
			t.Fatalf("handler missing for %q", def.Name)
		}
	}
}

func TestParseToolsRejectsInvalidDefinitions(t *testing.T) {
	t.Parallel()

	cases := map[string]struct{ data, want string }{
		"definitions": {data: `{"name":"broken"}`, want: "parse tool definitions"},
		"unparsable schema": {
			data: `[{"name":"broken","description":"","inputSchema":{"type":7}}]`,
			want: "tool broken: parse input schema",
		},
		"unresolvable schema": {
			data: `[{"name":"broken","description":"",` +
				`"inputSchema":{"type":"object","properties":{"a":{"$ref":"#/missing"}}}}]`,
			want: "tool broken: resolve input schema",
		},
	}

	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			reg, err := parseTools([]byte(testCase.data))
			if err == nil || !strings.Contains(err.Error(), testCase.want) {
				t.Fatalf("parseTools(%s) = %+v, %v; want an error containing %q",
					testCase.data, reg, err, testCase.want)
			}
		})
	}
}

func TestParseAuditAdvisories(t *testing.T) {
	t.Parallel()

	names, ok := parseAuditAdvisories([]byte(`{"advisories":{"foo/bar":[{"cve":"x"}],"baz/qux":[]}}`))
	if !ok {
		t.Fatal("expected valid audit JSON to parse")
	}

	if len(names) != 2 || names[0] != "baz/qux" || names[1] != "foo/bar" {
		t.Fatalf("got %v (want sorted [baz/qux foo/bar])", names)
	}

	if _, ok := parseAuditAdvisories([]byte("not json")); ok {
		t.Fatal("expected parse failure on non-JSON")
	}

	if names, ok := parseAuditAdvisories([]byte(`{"advisories":{}}`)); !ok || len(names) != 0 {
		t.Fatalf("clean audit: got %v ok=%v", names, ok)
	}
	// What composer actually prints for a clean audit: PHP's empty array.
	if names, ok := parseAuditAdvisories([]byte(`{"advisories":[],"abandoned":[]}`)); !ok || len(names) != 0 {
		t.Fatalf("clean audit as []: got %v ok=%v", names, ok)
	}
}
