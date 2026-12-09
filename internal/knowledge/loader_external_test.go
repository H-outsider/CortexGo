package knowledge

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// buildPDF writes a minimal PDF with a correct cross-reference table. Each
// page gets one content stream; an empty string produces an image-only page.
func buildPDF(t *testing.T, path string, pages ...string) {
	t.Helper()
	objects := []string{"<< /Type /Catalog /Pages 2 0 R >>", ""}
	var kids []string
	for _, text := range pages {
		pageID := len(objects) + 1
		contentID := pageID + 1
		kids = append(kids, fmt.Sprintf("%d 0 R", pageID))
		stream := ""
		if text != "" {
			stream = fmt.Sprintf("BT /F1 12 Tf (%s) Tj ET", text)
		}
		objects = append(objects,
			fmt.Sprintf("<< /Type /Page /Parent 2 0 R /Contents %d 0 R /Resources << /Font << /F1 << /Type /Font /Subtype /Type1 /BaseFont /Helvetica >> >> >> >>", contentID),
			fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(stream), stream))
	}
	objects[1] = fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", strings.Join(kids, " "), len(pages))
	var b bytes.Buffer
	b.WriteString("%PDF-1.4\n")
	offsets := make([]int, len(objects))
	for n, object := range objects {
		offsets[n] = b.Len()
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", n+1, object)
	}
	xref := b.Len()
	fmt.Fprintf(&b, "xref\n0 %d\n0000000000 65535 f \n", len(objects)+1)
	for _, offset := range offsets {
		fmt.Fprintf(&b, "%010d 00000 n \n", offset)
	}
	fmt.Fprintf(&b, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, xref)
	if err := os.WriteFile(path, b.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

// fakeTools installs shell scripts as the only executables on PATH.
func fakeTools(t *testing.T, scripts map[string]string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake tools use /bin/sh")
	}
	dir := t.TempDir()
	for name, body := range scripts {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
}

func TestFileLoaderLoadsPDFPagesWithNumbers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "guide.pdf")
	buildPDF(t, path, "First page", "", "Third page")
	document, err := fileLoaderFor(path).Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(document.Pages) != 2 || document.Pages[0].Number != 1 || document.Pages[1].Number != 3 {
		t.Fatalf("pages=%#v", document.Pages)
	}
	if document.Content != "First page\n\nThird page" {
		t.Fatalf("content=%q", document.Content)
	}
	chunks, err := SplitDocument(document, ChunkOptions{})
	if err != nil || len(chunks) != 2 || CitationForChunk(chunks[1]).Page != 3 {
		t.Fatalf("chunks=%#v err=%v", chunks, err)
	}
}

func TestFileLoaderEnforcesPDFLimits(t *testing.T) {
	path := filepath.Join(t.TempDir(), "limits.pdf")
	buildPDF(t, path, "one", "two")
	policy := fileLoaderFor(path).Policy
	pages := policy
	pages.MaxArchiveEntries = 1
	if _, err := (FileLoader{Policy: pages}).Load(path); !errors.Is(err, ErrDocumentTooLarge) {
		t.Fatalf("page limit error=%v", err)
	}
	text := policy
	text.MaxExtractedTextSize = 4
	if _, err := (FileLoader{Policy: text}).Load(path); !errors.Is(err, ErrDocumentTooLarge) {
		t.Fatalf("text limit error=%v", err)
	}
}

const fakePDFToPPM = `prefix="$3"
for n in 10 2 1; do printf 'png' > "$prefix-$n.png"; done`

func TestFileLoaderOCRsImageOnlyPDFInPageOrder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "scan.pdf")
	buildPDF(t, path, "")
	fakeTools(t, map[string]string{
		"pdftoppm":  fakePDFToPPM,
		"tesseract": `name="${1##*/}"; echo "text of $name"`,
	})
	document, err := fileLoaderFor(path).Load(path)
	if err != nil {
		t.Fatal(err)
	}
	want := []DocumentPage{{1, "text of page-1.png"}, {2, "text of page-2.png"}, {10, "text of page-10.png"}}
	if len(document.Pages) != len(want) {
		t.Fatalf("pages=%#v", document.Pages)
	}
	for n := range want {
		if document.Pages[n] != want[n] {
			t.Fatalf("page %d=%#v want %#v", n, document.Pages[n], want[n])
		}
	}
}

func TestFileLoaderOCRGuards(t *testing.T) {
	path := filepath.Join(t.TempDir(), "scan.pdf")
	buildPDF(t, path, "")
	policy := fileLoaderFor(path).Policy

	t.Run("missing tools", func(t *testing.T) {
		fakeTools(t, nil)
		if _, err := (FileLoader{Policy: policy}).Load(path); err == nil || !strings.Contains(err.Error(), "pdftoppm") {
			t.Fatalf("error=%v", err)
		}
	})
	t.Run("missing tesseract", func(t *testing.T) {
		fakeTools(t, map[string]string{"pdftoppm": fakePDFToPPM})
		if _, err := (FileLoader{Policy: policy}).Load(path); err == nil || !strings.Contains(err.Error(), "tesseract") {
			t.Fatalf("error=%v", err)
		}
	})
	t.Run("render failure reports stderr", func(t *testing.T) {
		fakeTools(t, map[string]string{"pdftoppm": "echo 'broken pdf' >&2; exit 3", "tesseract": "exit 0"})
		_, err := (FileLoader{Policy: policy}).Load(path)
		if err == nil || !strings.Contains(err.Error(), "render PDF pages") || !strings.Contains(err.Error(), "broken pdf") {
			t.Fatalf("error=%v", err)
		}
	})
	t.Run("no rendered pages", func(t *testing.T) {
		fakeTools(t, map[string]string{"pdftoppm": "exit 0", "tesseract": "exit 0"})
		if _, err := (FileLoader{Policy: policy}).Load(path); err == nil || !strings.Contains(err.Error(), "no renderable pages") {
			t.Fatalf("error=%v", err)
		}
	})
	t.Run("too many rendered pages", func(t *testing.T) {
		fakeTools(t, map[string]string{"pdftoppm": fakePDFToPPM, "tesseract": "echo text"})
		limited := policy
		limited.MaxArchiveEntries = 2
		if _, err := (FileLoader{Policy: limited}).Load(path); !errors.Is(err, ErrDocumentTooLarge) {
			t.Fatalf("error=%v", err)
		}
	})
	t.Run("rendered page too large", func(t *testing.T) {
		fakeTools(t, map[string]string{"pdftoppm": fakePDFToPPM, "tesseract": "echo text"})
		limited := policy
		limited.MaxArchiveEntrySize = 2
		if _, err := (FileLoader{Policy: limited}).Load(path); !errors.Is(err, ErrDocumentTooLarge) {
			t.Fatalf("error=%v", err)
		}
	})
	t.Run("rendered data total too large", func(t *testing.T) {
		fakeTools(t, map[string]string{"pdftoppm": fakePDFToPPM, "tesseract": "echo text"})
		limited := policy
		limited.MaxArchiveExpandedSize = 5
		if _, err := (FileLoader{Policy: limited}).Load(path); !errors.Is(err, ErrDocumentTooLarge) {
			t.Fatalf("error=%v", err)
		}
	})
	t.Run("OCR output is bounded", func(t *testing.T) {
		fakeTools(t, map[string]string{
			"pdftoppm":  fakePDFToPPM,
			"tesseract": `i=0; while [ $i -lt 200 ]; do echo "ocr output line $i"; i=$((i+1)); done`,
		})
		limited := policy
		limited.MaxExtractedTextSize = 1024
		if _, err := (FileLoader{Policy: limited}).Load(path); !errors.Is(err, ErrDocumentTooLarge) {
			t.Fatalf("error=%v", err)
		}
	})
	t.Run("OCR failure", func(t *testing.T) {
		fakeTools(t, map[string]string{"pdftoppm": fakePDFToPPM, "tesseract": "exit 1"})
		if _, err := (FileLoader{Policy: policy}).Load(path); err == nil || !strings.Contains(err.Error(), "OCR page") {
			t.Fatalf("error=%v", err)
		}
	})
}

func TestLimitedOutputStopsAtLimit(t *testing.T) {
	output := &limitedOutput{limit: 4}
	if n, err := output.Write([]byte("ab")); n != 2 || err != nil {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if n, err := output.Write([]byte("cdef")); n != 2 || !errors.Is(err, ErrDocumentTooLarge) || !output.exceeded {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if n, err := output.Write([]byte("g")); n != 0 || !errors.Is(err, ErrDocumentTooLarge) {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if output.String() != "abcd" {
		t.Fatalf("buffer=%q", output.String())
	}
	if _, err := runCommandOutput(t.Context(), 0, "true"); !errors.Is(err, ErrDocumentTooLarge) {
		t.Fatalf("zero budget error=%v", err)
	}
}

// oleHeader makes http.DetectContentType report application/octet-stream,
// which is what legacy Office files look like to the MIME guard.
var oleHeader = []byte{0xd0, 0xcf, 0x11, 0xe0, 0xa1, 0xb1, 0x1a, 0xe1, 0, 0, 0, 0}

func TestFileLoaderConvertsLegacyOffice(t *testing.T) {
	path := filepath.Join(t.TempDir(), "report.doc")
	if err := os.WriteFile(path, oleHeader, 0o600); err != nil {
		t.Fatal(err)
	}
	fakeTools(t, map[string]string{"soffice": `name="${6##*/}"; printf '  legacy text  ' > "$5/${name%.*}.txt"`})
	document, err := fileLoaderFor(path).Load(path)
	if err != nil || document.Content != "legacy text" {
		t.Fatalf("document=%#v err=%v", document, err)
	}

	fakeTools(t, map[string]string{"soffice": `echo 'conversion crashed' >&2; exit 1`})
	if _, err := fileLoaderFor(path).Load(path); err == nil || !strings.Contains(err.Error(), "conversion crashed") {
		t.Fatalf("conversion failure error=%v", err)
	}

	fakeTools(t, map[string]string{"soffice": `name="${6##*/}"; printf '0123456789' > "$5/${name%.*}.txt"`})
	limited := fileLoaderFor(path).Policy
	limited.MaxExtractedTextSize = 4
	if _, err := (FileLoader{Policy: limited}).Load(path); !errors.Is(err, ErrDocumentTooLarge) {
		t.Fatalf("converted size error=%v", err)
	}

	fakeTools(t, nil)
	if _, err := fileLoaderFor(path).Load(path); err == nil || !strings.Contains(err.Error(), "LibreOffice") {
		t.Fatalf("missing soffice error=%v", err)
	}
}

func TestDetectOCR(t *testing.T) {
	fakeTools(t, map[string]string{"pdftoppm": "exit 0", "tesseract": "exit 0"})
	info := DetectOCR("", "zz-not-installed")
	if !info.Available || len(info.Languages) != 2 || len(info.Missing) != 1 || info.Missing[0] != "zz-not-installed" {
		t.Fatalf("info=%#v", info)
	}
	fakeTools(t, map[string]string{"tesseract": "exit 0"})
	if DetectOCR().Available {
		t.Fatal("OCR reported available without pdftoppm")
	}
}
