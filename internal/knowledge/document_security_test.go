package knowledge

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFileLoaderRejectsOversizedMismatchedAndEscapedFiles(t *testing.T) {
	root := t.TempDir()
	policy := DefaultDocumentSecurityPolicy()
	policy.AllowedRoots = []string{root}

	large := filepath.Join(root, "large.txt")
	if err := os.WriteFile(large, []byte("too large"), 0o600); err != nil {
		t.Fatal(err)
	}
	limited := policy
	limited.MaxFileSize = 4
	if _, err := (FileLoader{Policy: limited}).Load(large); !errors.Is(err, ErrDocumentTooLarge) {
		t.Fatalf("oversized error=%v", err)
	}

	fakePDF := filepath.Join(root, "fake.pdf")
	if err := os.WriteFile(fakePDF, []byte("plain text"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := (FileLoader{Policy: policy}).Load(fakePDF); !errors.Is(err, ErrDocumentMIME) {
		t.Fatalf("MIME error=%v", err)
	}

	outside := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outside, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := (FileLoader{Policy: policy}).Load(outside); !errors.Is(err, ErrDocumentPath) {
		t.Fatalf("path isolation error=%v", err)
	}

	target := filepath.Join(root, "target.txt")
	link := filepath.Join(root, "link.txt")
	if err := os.WriteFile(target, []byte("target"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := (FileLoader{Policy: policy}).Load(link); !errors.Is(err, ErrDocumentPath) {
		t.Fatalf("symlink error=%v", err)
	}
}

func TestFileLoaderRejectsUnsafeArchives(t *testing.T) {
	root := t.TempDir()
	policy := DefaultDocumentSecurityPolicy()
	policy.AllowedRoots = []string{root}

	bomb := filepath.Join(root, "bomb.docx")
	writeZip(t, bomb, map[string]string{"word/document.xml": strings.Repeat("A", 16*1024)})
	strictRatio := policy
	strictRatio.MaxCompressionRatio = 2
	if _, err := (FileLoader{Policy: strictRatio}).Load(bomb); !errors.Is(err, ErrArchiveBomb) {
		t.Fatalf("compression bomb error=%v", err)
	}

	zipSlip := filepath.Join(root, "zipslip.docx")
	writeZip(t, zipSlip, map[string]string{
		"word/document.xml": "<document>safe</document>",
		"../escape":         "bad",
	})
	if _, err := (FileLoader{Policy: policy}).Load(zipSlip); !errors.Is(err, ErrArchiveBomb) {
		t.Fatalf("zip slip error=%v", err)
	}

	external := filepath.Join(root, "external.docx")
	writeZip(t, external, map[string]string{
		"word/document.xml":            "<document>safe</document>",
		"word/_rels/document.xml.rels": `<Relationships><Relationship Target="https://evil.example/payload" TargetMode="External"/></Relationships>`,
	})
	if _, err := (FileLoader{Policy: policy}).Load(external); !errors.Is(err, ErrExternalDocumentReference) {
		t.Fatalf("external reference error=%v", err)
	}
}

func TestFileLoaderRejectsExternalHTMLAndHonorsTimeout(t *testing.T) {
	root := t.TempDir()
	policy := DefaultDocumentSecurityPolicy()
	policy.AllowedRoots = []string{root}

	html := filepath.Join(root, "external.html")
	if err := os.WriteFile(html, []byte(`<img src="https://evil.example/pixel"><p>content</p>`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := (FileLoader{Policy: policy}).Load(html); !errors.Is(err, ErrExternalDocumentReference) {
		t.Fatalf("external HTML error=%v", err)
	}

	text := filepath.Join(root, "timeout.txt")
	if err := os.WriteFile(text, []byte("content"), 0o600); err != nil {
		t.Fatal(err)
	}
	timed := policy
	timed.ParseTimeout = time.Nanosecond
	if _, err := (FileLoader{Policy: timed}).LoadContext(context.Background(), text); !errors.Is(err, ErrDocumentParseTimeout) {
		t.Fatalf("timeout error=%v", err)
	}
}
