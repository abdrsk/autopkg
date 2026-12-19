package main

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"
)

func loadText(t *testing.T, name, text string) *Config {
	t.Helper()
	doc, err := parseTOML(text)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	cfg := defaultConfig()
	if err := decodeConfig(cfg, doc); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return cfg
}

func flattenKeys(prefix string, m map[string]any, out *[]string) {
	for k, v := range m {
		if sub, ok := v.(map[string]any); ok {
			flattenKeys(prefix+k+".", sub, out)
		} else {
			*out = append(*out, prefix+k)
		}
	}
}

// The shipped, documented default config must mean exactly what the built-in
// defaults mean, and must mention every option the program understands.
func TestDefaultConfigFileMatchesBuiltInDefaults(t *testing.T) {
	got := loadText(t, "config.default.toml", defaultConfigText)
	if !reflect.DeepEqual(got, defaultConfig()) {
		t.Fatalf("packaging/config.default.toml differs from defaultConfig():\n got  %+v\n want %+v", got, defaultConfig())
	}
	doc, _ := parseTOML(defaultConfigText)
	var inFile []string
	flattenKeys("", doc, &inFile)
	sort.Strings(inFile)
	var want []string
	for _, k := range configKeys() {
		if k != "kernel.livepatch_command" && k != "shim.auto_queue" { // deprecated aliases, intentionally absent
			want = append(want, k)
		}
	}
	sort.Strings(want)
	if !reflect.DeepEqual(inFile, want) {
		t.Fatalf("default config file and decoder disagree about the options:\n file: %v\n code: %v", inFile, want)
	}
}

func TestExamplesLoad(t *testing.T) {
	files, _ := filepath.Glob("examples/*.toml")
	if len(files) < 5 {
		t.Fatalf("expected the example configs, found %d", len(files))
	}
	for _, f := range files {
		if _, err := loadConfig(f); err != nil {
			t.Errorf("%s: %v", f, err)
		}
	}
}

func TestEveryOptionIsDocumented(t *testing.T) {
	b, err := os.ReadFile("docs/configuration.md")
	if err != nil {
		t.Fatal(err)
	}
	doc := string(b)
	for _, k := range configKeys() {
		if !strings.Contains(doc, "`"+k+"`") {
			t.Errorf("docs/configuration.md does not document `%s`", k)
		}
	}
}

func TestDocSnippetsAreValidConfig(t *testing.T) {
	re := regexp.MustCompile("(?s)```toml\n(.*?)```")
	n := 0
	for _, f := range []string{"docs/examples.md", "docs/configuration.md", "README.md"} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for i, m := range re.FindAllStringSubmatch(string(b), -1) {
			loadText(t, f+" snippet "+string(rune('1'+i)), m[1])
			n++
		}
	}
	if n < 6 {
		t.Errorf("expected the recipe snippets to be checked, only found %d", n)
	}
}

func TestExampleFilesAreListedInDocs(t *testing.T) {
	b, _ := os.ReadFile("docs/examples.md")
	files, _ := filepath.Glob("examples/*.toml")
	for _, f := range files {
		if !strings.Contains(string(b), filepath.Base(f)) {
			t.Errorf("docs/examples.md does not list %s", f)
		}
	}
}
