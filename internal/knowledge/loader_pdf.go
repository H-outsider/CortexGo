package knowledge

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/ledongthuc/pdf"
)

type OCRInfo struct {
	Available bool
	Languages []string
	Missing   []string
}

// DetectOCR reports runtime OCR binaries and requested language packages.
func DetectOCR(languages ...string) OCRInfo {
	info := OCRInfo{Languages: append([]string(nil), languages...)}
	_, pdftoppm := exec.LookPath("pdftoppm")
	_, tesseract := exec.LookPath("tesseract")
	info.Available = pdftoppm == nil && tesseract == nil
	for _, lang := range languages {
		if lang == "" {
			continue
		}
		if _, err := os.Stat("/usr/share/tesseract-ocr/5/tessdata/" + lang + ".traineddata"); err != nil {
			info.Missing = append(info.Missing, lang)
		}
	}
	return info
}

func loadPDFPagesContext(ctx context.Context, path string, policy DocumentSecurityPolicy) ([]DocumentPage, error) {
	f, r, e := pdf.Open(path)
	if e != nil {
		return nil, e
	}
	defer f.Close()
	pageCount := r.NumPage()
	if pageCount < 0 || pageCount > policy.MaxArchiveEntries {
		return nil, fmt.Errorf("%w: PDF page count exceeds limit", ErrDocumentTooLarge)
	}
	pages := make([]DocumentPage, 0, pageCount)
	var extracted int64
	for number := 1; number <= pageCount; number++ {
		if err := contextError(ctx); err != nil {
			return nil, documentContextError(err)
		}
		text, err := r.Page(number).GetPlainText(nil)
		if err != nil {
			return nil, err
		}
		if text = strings.TrimSpace(text); text != "" {
			extracted += int64(len(text))
			if extracted > policy.MaxExtractedTextSize {
				return nil, ErrDocumentTooLarge
			}
			pages = append(pages, DocumentPage{Number: number, Content: text})
		}
	}
	if len(pages) > 0 {
		return pages, nil
	}
	return loadPDFOCRPagesContext(ctx, path, policy)
}

func joinDocumentPages(pages []DocumentPage) string {
	content := make([]string, 0, len(pages))
	for _, page := range pages {
		if strings.TrimSpace(page.Content) != "" {
			content = append(content, strings.TrimSpace(page.Content))
		}
	}
	return strings.Join(content, "\n\n")
}

// loadPDFOCRPagesContext renders image-only PDF pages and sends each page to
// Tesseract. The binaries are intentionally discovered at runtime so
// deployments can choose their own OCR installation (and tests can provide a
// fake executable).
func loadPDFOCRPagesContext(ctx context.Context, path string, policy DocumentSecurityPolicy) ([]DocumentPage, error) {
	if _, err := exec.LookPath("pdftoppm"); err != nil {
		return nil, fmt.Errorf("scanned PDF requires pdftoppm and tesseract")
	}
	if _, err := exec.LookPath("tesseract"); err != nil {
		return nil, fmt.Errorf("scanned PDF requires tesseract (install Tesseract OCR)")
	}
	dir, err := os.MkdirTemp("", "cortexgo-pdf-ocr-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	prefix := filepath.Join(dir, "page")
	if err := runCommand(ctx, "pdftoppm", "-png", path, prefix); err != nil {
		return nil, fmt.Errorf("render PDF pages: %w", err)
	}
	pages, err := filepath.Glob(prefix + "-*.png")
	if err != nil || len(pages) == 0 {
		return nil, fmt.Errorf("PDF contains no renderable pages")
	}
	sort.Slice(pages, func(i, j int) bool {
		num := func(p string) int {
			b := filepath.Base(p)
			b = strings.TrimSuffix(strings.TrimPrefix(b, "page-"), ".png")
			n, _ := strconv.Atoi(b)
			return n
		}
		return num(pages[i]) < num(pages[j])
	})
	if len(pages) > policy.MaxArchiveEntries {
		return nil, fmt.Errorf("%w: PDF rendered too many pages", ErrDocumentTooLarge)
	}
	lang := os.Getenv("CORTEXGO_OCR_LANG")
	if lang == "" {
		lang = "eng"
	}
	var out []DocumentPage
	var extracted int64
	var rendered int64
	for _, page := range pages {
		info, statErr := os.Stat(page)
		if statErr != nil {
			return nil, statErr
		}
		if info.Size() > policy.MaxArchiveEntrySize {
			return nil, fmt.Errorf("%w: rendered PDF page is too large", ErrDocumentTooLarge)
		}
		rendered += info.Size()
		if rendered > policy.MaxArchiveExpandedSize {
			return nil, fmt.Errorf("%w: rendered PDF data exceeds limit", ErrDocumentTooLarge)
		}
		b, e := runCommandOutput(ctx, policy.MaxExtractedTextSize-extracted, "tesseract", page, "stdout", "-l", lang)
		if e != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, documentContextError(ctxErr)
			}
			return nil, fmt.Errorf("OCR page %s: %w", filepath.Base(page), e)
		}
		extracted += int64(len(b))
		if s := strings.TrimSpace(string(b)); s != "" {
			base := filepath.Base(page)
			number, _ := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(base, "page-"), ".png"))
			out = append(out, DocumentPage{Number: number, Content: s})
		}
	}
	return out, nil
}
