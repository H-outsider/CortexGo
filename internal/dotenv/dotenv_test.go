package dotenv

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadFileParsesValues(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	content := strings.Join([]string{
		"# comment",
		"",
		"export DOTENV_TEST_PLAIN=hello",
		"DOTENV_TEST_DOUBLE=\"double value\"",
		"DOTENV_TEST_SINGLE='single value'",
		"DOTENV_TEST_COMMENT=value # trailing comment",
		"DOTENV_TEST_EMPTY=",
	}, "\n")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{
		"DOTENV_TEST_PLAIN",
		"DOTENV_TEST_DOUBLE",
		"DOTENV_TEST_SINGLE",
		"DOTENV_TEST_COMMENT",
		"DOTENV_TEST_EMPTY",
	} {
		t.Cleanup(func() { os.Unsetenv(key) })
	}

	if err := LoadFile(path); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{
		"DOTENV_TEST_PLAIN":   "hello",
		"DOTENV_TEST_DOUBLE":  "double value",
		"DOTENV_TEST_SINGLE":  "single value",
		"DOTENV_TEST_COMMENT": "value",
		"DOTENV_TEST_EMPTY":   "",
	} {
		if got := os.Getenv(key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
}

func TestLoadFileKeepsExistingEnvironment(t *testing.T) {
	t.Setenv("DOTENV_TEST_OVERRIDE", "from-env")
	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, []byte("DOTENV_TEST_OVERRIDE=from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := LoadFile(path); err != nil {
		t.Fatal(err)
	}
	if got := os.Getenv("DOTENV_TEST_OVERRIDE"); got != "from-env" {
		t.Fatalf("DOTENV_TEST_OVERRIDE = %q, want %q", got, "from-env")
	}
}

func TestLoadFileIgnoresMissingFile(t *testing.T) {
	if err := LoadFile(filepath.Join(t.TempDir(), "missing.env")); err != nil {
		t.Fatal(err)
	}
}

func TestLoadSearchesParentDirectories(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ".env"), []byte("DOTENV_TEST_PARENT=found\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	nested := filepath.Join(root, "a", "b")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(nested)
	t.Cleanup(func() { os.Unsetenv("DOTENV_TEST_PARENT") })

	if err := Load(); err != nil {
		t.Fatal(err)
	}
	if got := os.Getenv("DOTENV_TEST_PARENT"); got != "found" {
		t.Fatalf("DOTENV_TEST_PARENT = %q, want %q", got, "found")
	}
}

func TestLoadFileRejectsMalformedLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, []byte("not-a-pair\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	err := LoadFile(path)
	if err == nil || !strings.Contains(err.Error(), "expected KEY=value") {
		t.Fatalf("err = %v", err)
	}
}
