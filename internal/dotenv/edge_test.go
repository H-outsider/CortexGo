package dotenv

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadFileEdgeCases(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	content := "\uFEFFDOTENV_EDGE_BOM=bom\n" +
		"DOTENV_EDGE_DQ_COMMENT=\"quoted # value\" # trailing comment\n" +
		"DOTENV_EDGE_SQ_COMMENT='single' # trailing comment\n" +
		"export\tDOTENV_EDGE_TAB_EXPORT=tab\n" +
		"DOTENV_EDGE_TAB_COMMENT=value\t# comment\n" +
		"DOTENV_EDGE_HASH=abc#def\n" +
		"DOTENV_EDGE_EQUALS=a=b=c\n" +
		"DOTENV_EDGE_CRLF=crlf\r\n" +
		"  # indented comment\n" +
		"DOTENV_EDGE_UNTERMINATED=\"open\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"DOTENV_EDGE_BOM":          "bom",
		"DOTENV_EDGE_DQ_COMMENT":   "quoted # value",
		"DOTENV_EDGE_SQ_COMMENT":   "single",
		"DOTENV_EDGE_TAB_EXPORT":   "tab",
		"DOTENV_EDGE_TAB_COMMENT":  "value",
		"DOTENV_EDGE_HASH":         "abc#def",
		"DOTENV_EDGE_EQUALS":       "a=b=c",
		"DOTENV_EDGE_CRLF":         "crlf",
		"DOTENV_EDGE_UNTERMINATED": "\"open",
	}
	for key := range want {
		t.Cleanup(func() { os.Unsetenv(key) })
	}
	if err := LoadFile(path); err != nil {
		t.Fatal(err)
	}
	for key, value := range want {
		if got, ok := os.LookupEnv(key); !ok || got != value {
			t.Errorf("%s = %q (set=%t), want %q", key, got, ok, value)
		}
	}
}

func TestLoadFileRejectsEmptyKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, []byte("=value\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := LoadFile(path); err == nil {
		t.Fatal("expected error for empty key")
	}
}

func TestLoadFileReportsUnreadablePath(t *testing.T) {
	if err := LoadFile(t.TempDir()); err == nil {
		t.Fatal("expected error when path is a directory")
	}
}
