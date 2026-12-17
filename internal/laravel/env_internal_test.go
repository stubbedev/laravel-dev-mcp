package laravel

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stubbedev/laraveld/internal/testfs"
)

const (
	liveDatabase = "app"
	stagingEnv   = "staging"
)

func TestEnvFileIsChosenAsLaravelChoosesIt(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	testfs.WriteTree(t, dir, map[string]string{
		DotEnv:                      "DB_DATABASE=" + liveDatabase + "\nDB_USERNAME=root\n",
		SpecificEnvFile(testingEnv): "DB_DATABASE=app_testing\n",
		SpecificEnvFile(stagingEnv): "DB_DATABASE=app_staging\n",
		SpecificEnvFile("1"):        "DB_DATABASE=app_true\n",
		"phpunit.xml":               `<phpunit><php><env name="DB_HOST" value="127.0.0.1"/></php></phpunit>`,
	})

	cache := NewCache()

	cases := []struct {
		name     string
		envName  string
		appEnv   string
		database string
	}{
		{name: "live", envName: "", appEnv: "", database: liveDatabase},
		{name: "--env", envName: testingEnv, appEnv: "", database: "app_testing"},
		{name: "--env over APP_ENV", envName: testingEnv, appEnv: stagingEnv, database: "app_testing"},
		{name: "APP_ENV", envName: "", appEnv: stagingEnv, database: "app_staging"},
		{name: "--env without its file", envName: "local", appEnv: stagingEnv, database: "app_staging"},
		{name: "APP_ENV without its file", envName: "", appEnv: "local", database: liveDatabase},
		{name: "APP_ENV cast as env() casts it", envName: "", appEnv: "true", database: "app_true"},
		{name: "falsy APP_ENV", envName: "", appEnv: "0", database: liveDatabase},
	}

	for _, testCase := range cases {
		process := func(key string) (string, bool) {
			return testCase.appEnv, key == appEnvKey && testCase.appEnv != ""
		}

		project := newProject(t, dir, Options{EnvName: testCase.envName, PHP: nil, Cache: cache, ProcessEnv: process})

		env := project.env.files
		if env["DB_DATABASE"] != testCase.database {
			t.Errorf("%s: DB_DATABASE = %q, want %q", testCase.name, env["DB_DATABASE"], testCase.database)
		}

		if username, set := env["DB_USERNAME"]; set != (testCase.database == liveDatabase) ||
			set && username != "root" {
			t.Errorf("%s: DB_USERNAME = %q, %v; want it only from .env, which %s replaces",
				testCase.name, username, set, SpecificEnvFile("<env>"))
		}

		checkEnvFileName(t, testCase.name, project, SelectEnvFile(dir, testCase.envName, process), testCase.database)
	}

	underTests := newProject(t, dir, Options{EnvName: testingEnv, PHP: nil, Cache: cache, ProcessEnv: nil}).env.files
	if underTests["DB_HOST"] != "127.0.0.1" {
		t.Errorf("phpunit overlay: DB_HOST = %q", underTests["DB_HOST"])
	}
}

func checkEnvFileName(t *testing.T, name string, project *Project, selected, database string) {
	t.Helper()

	named, err := project.EnvFile(project.EnvFileName())
	if err != nil || named["DB_DATABASE"] != database {
		t.Errorf("%s: EnvFileName %s holds DB_DATABASE = %q, %v; want %q",
			name, project.EnvFileName(), named["DB_DATABASE"], err, database)
	}

	if selected != project.EnvFileName() {
		t.Errorf("%s: SelectEnvFile = %s, want the Project's %s", name, selected, project.EnvFileName())
	}
}

func TestEnvFileIsNotADirectory(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	testfs.Write(t, filepath.Join(dir, DotEnv), "DB_DATABASE="+liveDatabase+"\n")
	testfs.Mkdir(t, filepath.Join(dir, SpecificEnvFile(stagingEnv)))

	env := newProject(t, dir, Options{EnvName: stagingEnv, PHP: nil, Cache: nil, ProcessEnv: nil}).env.files
	if env["DB_DATABASE"] != liveDatabase {
		t.Errorf("DB_DATABASE = %q, want .env's app", env["DB_DATABASE"])
	}
}

func TestNewFailsOnTheEnvFilePhpdotenvRejects(t *testing.T) {
	t.Parallel()

	const invalid = "APP_NAME=Acme\nAPP_URL=http://acme.test extra\n"

	cases := []struct {
		name    string
		files   map[string]string
		envName string
		invalid string
	}{
		{name: ".env", files: map[string]string{DotEnv: invalid}, envName: "", invalid: DotEnv},
		{
			name:    "the --env file",
			files:   map[string]string{DotEnv: "APP_NAME=Acme\n", SpecificEnvFile(stagingEnv): invalid},
			envName: stagingEnv,
			invalid: SpecificEnvFile(stagingEnv),
		},
		{
			name:    "not the .env the --env file replaces",
			files:   map[string]string{DotEnv: invalid, SpecificEnvFile(stagingEnv): "APP_NAME=Acme\n"},
			envName: stagingEnv,
			invalid: "",
		},
	}

	for _, testCase := range cases {
		dir := t.TempDir()
		testfs.WriteTree(t, dir, testCase.files)

		_, err := New(dir, Options{EnvName: testCase.envName, PHP: nil, Cache: nil, ProcessEnv: nil})
		if testCase.invalid == "" {
			if err != nil {
				t.Errorf("%s: New = %v, want no error", testCase.name, err)
			}

			continue
		}

		want := filepath.Join(dir, testCase.invalid) + ": invalid env file: line 2: unexpected whitespace"
		if !errors.Is(err, ErrInvalidEnvFile) || !errors.Is(err, errDotEnvWhitespace) || err.Error() != want {
			t.Errorf("%s: New = %v, want %q", testCase.name, err, want)
		}
	}
}

func TestNewFailsOnAPHPUnitConfigItCannotParseForTesting(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	testfs.WriteTree(t, dir, map[string]string{
		DotEnv:             "DB_HOST=db\n",
		"phpunit.xml":      `<phpunit><php><env name="DB_HOST" value="127.0.0.1"/></php>`,
		"phpunit.xml.dist": `<phpunit><php><env name="DB_HOST" value="10.0.0.1"/></php></phpunit>`,
	})

	_, err := New(dir, Options{EnvName: testingEnv, PHP: nil, Cache: nil, ProcessEnv: nil})
	if !errors.Is(err, ErrInvalidEnvFile) || !strings.HasPrefix(err.Error(), filepath.Join(dir, "phpunit.xml")+": ") {
		t.Errorf("New = %v, want the phpunit.xml parse error wrapping %v", err, ErrInvalidEnvFile)
	}

	_, err = New(dir, Options{EnvName: "", PHP: nil, Cache: nil, ProcessEnv: nil})
	if err != nil {
		t.Errorf("New outside testing = %v, want phpunit.xml unread", err)
	}
}

func TestEnvFileFailsOnAFilePhpdotenvRejects(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	testfs.Write(t, filepath.Join(dir, EnvExample), "APP_NAME=\"Acme\n")

	project := newProject(t, dir, Options{EnvName: "", PHP: nil, Cache: nil, ProcessEnv: nil})

	vars, err := project.EnvFile(EnvExample)
	if !errors.Is(err, ErrInvalidEnvFile) || !errors.Is(err, errDotEnvQuote) {
		t.Errorf("EnvFile(%s) = %v, %v; want the missing closing quote", EnvExample, vars, err)
	}

	vars, err = project.EnvFile(DotEnv)
	if err != nil || len(vars) != 0 {
		t.Errorf("EnvFile(%s) = %v, %v; want a missing file to read as empty", DotEnv, vars, err)
	}
}

func TestEnvAccessorsResolveAsEnvDoes(t *testing.T) {
	t.Parallel()

	const (
		def   = "default"
		value = "value"
	)

	dir := t.TempDir()

	err := os.WriteFile(filepath.Join(dir, DotEnv), []byte("EMPTY=\nNULL=null\nBLANK=(empty)\nOFF=false\nON=(true)\n"+
		"ZERO=0\nQUOTED=\"'"+value+"'\"\nPLAIN="+value+"\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	proj := newProject(t, dir, Options{EnvName: "", PHP: nil, Cache: nil, ProcessEnv: nil})

	cases := []struct {
		key   string
		value string
		set   bool
		envOr string
		env   string
	}{
		{key: "UNSET", value: "", set: false, envOr: def, env: def},
		{key: "EMPTY", value: "", set: true, envOr: "", env: def},
		{key: "NULL", value: "", set: true, envOr: "", env: def},
		{key: "BLANK", value: "", set: true, envOr: "", env: def},
		{key: "OFF", value: "", set: true, envOr: "", env: def},
		{key: "ON", value: "1", set: true, envOr: "1", env: "1"},
		{key: "ZERO", value: "0", set: true, envOr: "0", env: "0"},
		{key: "QUOTED", value: value, set: true, envOr: value, env: value},
		{key: "PLAIN", value: value, set: true, envOr: value, env: value},
	}

	for _, want := range cases {
		got, set := proj.LookupEnv(want.key)
		if got != want.value || set != want.set {
			t.Errorf("LookupEnv(%s) = %q, %v; want %q, %v", want.key, got, set, want.value, want.set)
		}

		if got := proj.EnvOr(want.key, def); got != want.envOr {
			t.Errorf("EnvOr(%s) = %q, want %q", want.key, got, want.envOr)
		}

		if got := proj.Env(want.key, def); got != want.env {
			t.Errorf("Env(%s) = %q, want %q", want.key, got, want.env)
		}
	}
}

func TestParseDotEnv(t *testing.T) {
	t.Parallel()

	content := "APP_NAME=Laravel\n" +
		"# comment\n" +
		"DB_PASSWORD=\"se cret\"\n" +
		"DB_DATABASE='mydb'\n" +
		"EMPTY=\n" +
		"NOEQ\n"

	env, err := readDotEnv(content)
	if err != nil {
		t.Fatal(err)
	}

	checks := map[string]string{
		"APP_NAME":    "Laravel",
		"DB_PASSWORD": "se cret",
		"DB_DATABASE": "mydb",
		"EMPTY":       "",
	}
	for k, want := range checks {
		if env[k] != want {
			t.Errorf("env[%q] = %q, want %q", k, env[k], want)
		}
	}

	if _, ok := env["NOEQ"]; ok {
		t.Error("NOEQ should be skipped")
	}
}

func TestParseDotEnvReadsPastALineOverOneMebibyte(t *testing.T) {
	t.Parallel()

	long := strings.Repeat("x", 2<<20)

	env, err := readDotEnv("FIRST=1\nCERT=\"" + long + "\"\nLAST='after'\n")
	if err != nil || env["FIRST"] != "1" || env["CERT"] != long || env["LAST"] != "after" {
		t.Fatalf(
			"parsed FIRST=%q, CERT of %d bytes, LAST=%q (%v); want every key",
			env["FIRST"],
			len(env["CERT"]),
			env["LAST"],
			err,
		)
	}
}

// readDotEnv parses and loads content without a process environment.
func readDotEnv(content string) (map[string]string, error) {
	entries, err := parseDotEnv([]byte(content))
	if err != nil {
		return nil, err
	}

	return loadDotEnv(entries, noProcessEnv), nil
}

// wantParsedDotEnv fails t unless content parses to want.
func wantParsedDotEnv(t *testing.T, content string, want map[string]string) {
	t.Helper()

	got, err := readDotEnv(content)
	if err != nil || !maps.Equal(got, want) {
		t.Errorf("parseDotEnv(%q) = %q, %v; want %q", content, got, err, want)
	}
}

func TestParseDotEnvAsPhpdotenvComments(t *testing.T) {
	t.Parallel()

	content := "# This is a comment\nCFOO=cbar\n#CBAR=baz\n#CZOO=goo # a comment on a commented row\n" +
		"CSPACED=\"with spaces\" # this is a comment\n" +
		"CQUOTES=\"a value with a # character\" # this is a comment\n" +
		`CQUOTESWITHQUOTE="a # & a quote \" inside quotes" # " this is a comment` + "\n" +
		"CEMPTY= # comment with empty variable\nCEMPTY2=# comment with empty variable\n" +
		"FOOO=foo# comment with no space\nBOOLEAN=yes # (yes, no)\n\nCNULL=\n\n## comment ##\n" +
		"SINGLE='a # b' # c\n   # indented\nAFTER=1 # example=\"unterminated\n"

	wantParsedDotEnv(t, content, map[string]string{
		"CFOO": "cbar", "CSPACED": "with spaces", "CQUOTES": "a value with a # character",
		"CQUOTESWITHQUOTE": `a # & a quote " inside quotes`, "CEMPTY": "", "CEMPTY2": "", "FOOO": "foo",
		"BOOLEAN": "yes", "CNULL": "", "SINGLE": "a # b", "AFTER": "1",
	})
}

func TestParseDotEnvAsPhpdotenvQuotesAndEscapes(t *testing.T) {
	t.Parallel()

	content := "QEQUALS=\"pgsql:host=localhost;dbname=test\"\nQNULL=\"\"\nQWHITESPACE = \"no space\"\n" +
		`QESCAPED="a quote (\") or a backslash (\\)"` + "\n" +
		`QSLASH="iiii\\n"` + "\n" + `SQSLASH='iiii\\n'` + "\n" +
		`ND="a\nb\tc\fd\re\vf"` + "\n" + `NS='a\nb'` + "\n" + `UNQUOTED=\n\q` + "\n" +
		`DOLLAR="\$5"` + "\n" + "SPVAR6=secret!@#\nSPVAR7='secret!@#'\nSPVAR8=\"secret!@#\"\n"

	wantParsedDotEnv(t, content, map[string]string{
		"QEQUALS": "pgsql:host=localhost;dbname=test", "QNULL": "", "QWHITESPACE": "no space",
		"QESCAPED": `a quote (") or a backslash (\)`, "QSLASH": `iiii\n`, "SQSLASH": `iiii\\n`,
		"ND": "a\nb\tc\fd\re\vf", "NS": `a\nb`, "UNQUOTED": `\n\q`, "DOLLAR": "$5",
		"SPVAR6": "secret!@", "SPVAR7": "secret!@#", "SPVAR8": "secret!@#",
	})
}

func TestParseDotEnvAsPhpdotenvExport(t *testing.T) {
	t.Parallel()

	content := "export\tEFOO=\"ebar\"\nexport EBAR = \"baz\"\nexport \"EDQUOTED\" = 123\n" +
		"export 'ESQUOTED' = 456\nexport E=789\nexport    ENULL=\"\"\nexportFOO=xbar\n"

	wantParsedDotEnv(t, content, map[string]string{
		"EFOO": "ebar", "EBAR": "baz", "EDQUOTED": "123", "ESQUOTED": "456", "E": "789", "ENULL": "",
		"exportFOO": "xbar",
	})
}

func TestParseDotEnvAsPhpdotenvMultiline(t *testing.T) {
	t.Parallel()

	content := "TEST=\"test\n     test\\\"test\\\"\n     test\"\nHASH=\"one # data\ntwo\"\n" +
		"CLOSED=\"one\n\" # close\nSPACED=\"one\r\n\"  \nB=2\n"

	wantParsedDotEnv(t, content, map[string]string{
		"TEST": "test\n     test\"test\"\n     test", "HASH": "one # data\ntwo",
		"CLOSED": "one\n", "SPACED": "one\n", "B": "2",
	})
}

func TestParseDotEnvAsPhpdotenvInterpolation(t *testing.T) {
	t.Parallel()

	content := "NVAR1=\"Hellō\"\nNVAR2=\"World!\"\nNVAR3=\"{$NVAR1} {$NVAR2}\"\n" +
		"NVAR4=\"${NVAR1} ${NVAR2}\"\nNVAR5=\"$NVAR1 {NVAR2}\"\nN.VAR6=\"Special Value\"\n" +
		"NVAR7=\"${N.VAR6}\"\nNVAR8=\"\"\nNVAR9=\"${NVAR8}\"\nNVAR10=\"${NVAR888}\"\n" +
		"NVAR11=\"NVAR1\"\nNVAR12=\"${${NVAR11}}\"\nNVAR13='${${NVAR11}}'\n" +
		"NVAR14='${NVAR1} ${NVAR2}'\nNVAR15=\"\\${NVAR1} \\${NVAR2}\"\nUNQUOTED=${NVAR2}x\n" +
		"LATER=${DEFINED_BELOW}\nDEFINED_BELOW=1\n"

	wantParsedDotEnv(t, content, map[string]string{
		"NVAR1": "Hellō", "NVAR2": "World!", "NVAR3": "{$NVAR1} {$NVAR2}", "NVAR4": "Hellō World!",
		"NVAR5": "$NVAR1 {NVAR2}", "N.VAR6": "Special Value", "NVAR7": "Special Value",
		"NVAR8": "", "NVAR9": "", "NVAR10": "${NVAR888}", "NVAR11": "NVAR1", "NVAR12": "Hellō",
		"NVAR13": "${${NVAR11}}", "NVAR14": "${NVAR1} ${NVAR2}", "NVAR15": "${NVAR1} ${NVAR2}",
		"UNQUOTED": "World!x", "LATER": "${DEFINED_BELOW}", "DEFINED_BELOW": "1",
	})
}

func TestParseDotEnvAsPhpdotenvBareNameUnsets(t *testing.T) {
	t.Parallel()

	content := "FOO=1\nFOO\nBAR=2\nBAR=3\n"

	wantParsedDotEnv(t, content, map[string]string{"BAR": "3"})
}

func TestParseDotEnvAsPhpdotenvByteOrderMark(t *testing.T) {
	t.Parallel()

	content := "\xEF\xBB\xBF# c\nKEY=1\n"

	wantParsedDotEnv(t, content, map[string]string{"KEY": "1"})
	wantParsedDotEnv(t, "", map[string]string{})
}

func TestParseDotEnvRejectsWhatPhpdotenvRejects(t *testing.T) {
	t.Parallel()

	cases := []struct {
		content string
		want    error
	}{
		{content: "FOO=bar baz\n", want: errDotEnvWhitespace},
		{content: `FOO="a"b`, want: errDotEnvWhitespace},
		{content: "A=1\n=\n", want: errDotEnvEquals},
		{content: "FOO_ASD!=BAZ\n", want: errDotEnvName},
		{content: "\xC3=1\n", want: errDotEnvName},
		{content: `export "FOO="bar baz"`, want: errDotEnvName},
		{content: "  NOEQ\n", want: errDotEnvName},
		{content: `FOO="\q"`, want: errDotEnvEscape},
		{content: "TEST='erert\n", want: errDotEnvQuote},
		{content: "A=\"oops\nB=keep\n", want: errDotEnvQuote},
		{content: `TEST="\`, want: errDotEnvQuote},
	}

	for _, testCase := range cases {
		got, err := readDotEnv(testCase.content)
		if !errors.Is(err, testCase.want) {
			t.Errorf("parseDotEnv(%q) = %q, %v; want %v", testCase.content, got, err, testCase.want)
		}
	}
}

func TestEnvStripsAnInlineComment(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	content := "CACHE_PREFIX= # none\nAPP_NAME=\"Acme # Shop\" # name\n"

	err := os.WriteFile(filepath.Join(dir, DotEnv), []byte(content), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	proj := newProject(t, dir, Options{EnvName: "", PHP: nil, Cache: nil, ProcessEnv: nil})

	if got, set := proj.LookupEnv("CACHE_PREFIX"); got != "" || !set {
		t.Errorf("LookupEnv(CACHE_PREFIX) = %q, %v; want empty and set", got, set)
	}

	if got := proj.EnvOr("APP_NAME", ""); got != "Acme # Shop" {
		t.Errorf("EnvOr(APP_NAME) = %q, want %q", got, "Acme # Shop")
	}
}

func TestProcessEnvWinsOverTheEnvFilesEvenWhenEmpty(t *testing.T) {
	t.Parallel()

	const def = "default"

	dir := t.TempDir()
	testfs.Write(t, filepath.Join(dir, DotEnv),
		"SERVER_PORT=8000\nBLANKED=file\nHOST=${PROC_HOST}:${SERVER_PORT}\nPROC_HOST=file\nFILE_ONLY=kept\n")
	testfs.Mkdir(t, filepath.Join(dir, "config"))
	testfs.Write(t, filepath.Join(dir, "config", "reverb.php"),
		"<?php return ['port' => env('SERVER_PORT', 8080), 'blanked' => env('BLANKED', 'd')];\n")

	process := map[string]string{"SERVER_PORT": "9000", "BLANKED": "", "PROC_HOST": "proc"}
	proj := newProject(t, dir, Options{EnvName: "", PHP: nil, Cache: nil, ProcessEnv: func(key string) (string, bool) {
		value, set := process[key]

		return value, set
	}})

	cases := []struct {
		key   string
		value string
		env   string
	}{
		{key: "SERVER_PORT", value: "9000", env: "9000"},
		{key: "BLANKED", value: "", env: def},
		{key: "HOST", value: "proc:9000", env: "proc:9000"},
		{key: "FILE_ONLY", value: "kept", env: "kept"},
	}

	for _, want := range cases {
		if got, set := proj.LookupEnv(want.key); got != want.value || !set {
			t.Errorf("LookupEnv(%s) = %q, %v; want %q, set", want.key, got, set, want.value)
		}

		if got := proj.EnvOr(want.key, def); got != want.value {
			t.Errorf("EnvOr(%s) = %q, want %q", want.key, got, want.value)
		}

		if got := proj.Env(want.key, def); got != want.env {
			t.Errorf("Env(%s) = %q, want %q", want.key, got, want.env)
		}
	}

	for key, want := range map[string]string{"reverb.port": "9000", "reverb.blanked": ""} {
		if got, found := proj.LookupConfigString(key); got != want || !found {
			t.Errorf("LookupConfigString(%s) = %q, %v; want %q, found", key, got, found, want)
		}
	}
}
