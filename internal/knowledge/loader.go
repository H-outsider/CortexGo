package knowledge

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"html"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/ledongthuc/pdf"
)

type Loader interface {
	Load(path string) (Document, error)
}

type ContextLoader interface {
	LoadContext(ctx context.Context, path string) (Document, error)
}

type FileLoader struct {
	Policy DocumentSecurityPolicy
}

func (l FileLoader) Load(path string) (Document, error) {
	return l.LoadContext(context.Background(), path)
}

func (l FileLoader) LoadContext(parent context.Context, path string) (Document, error) {
	policy := normalizeDocumentSecurityPolicy(l.Policy)
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, policy.ParseTimeout)
	defer cancel()
	resolved, ext, err := validateDocumentFile(path, policy)
	if err != nil {
		return Document{}, err
	}
	if ext == ".docx" || ext == ".xlsx" || ext == ".pptx" {
		if err := validateDocumentArchive(ctx, resolved, policy); err != nil {
			return Document{}, err
		}
	}
	var content string
	var pages []DocumentPage
	switch ext {
	case ".txt", ".md", ".markdown":
		b, e := readFileLimited(ctx, resolved, policy.MaxFileSize)
		err = e
		content = string(b)
	case ".html", ".htm":
		b, e := readFileLimited(ctx, resolved, policy.MaxFileSize)
		err = e
		if err == nil && !policy.AllowExternalReferences && htmlExternalReferencePattern.Match(b) {
			return Document{}, ErrExternalDocumentReference
		}
		content = stripHTML(string(b))
	case ".pdf":
		pages, err = loadPDFPagesContext(ctx, resolved, policy)
		content = joinDocumentPages(pages)
	case ".docx":
		content, err = loadDOCXContext(ctx, resolved, policy)
	case ".xlsx":
		content, err = loadXLSXContext(ctx, resolved, policy)
	case ".pptx":
		content, err = loadPPTXContext(ctx, resolved, policy)
	case ".doc", ".xls", ".ppt":
		content, err = loadLegacyOfficeContext(ctx, resolved, policy)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return Document{}, documentContextError(ctxErr)
	}
	if err != nil {
		return Document{}, fmt.Errorf("knowledge: parse %s: %w", ext, err)
	}
	if int64(len(content)) > policy.MaxExtractedTextSize {
		return Document{}, fmt.Errorf("%w: extracted text exceeds %d bytes", ErrDocumentTooLarge, policy.MaxExtractedTextSize)
	}
	if strings.TrimSpace(content) == "" {
		return Document{}, fmt.Errorf("knowledge: file content is empty")
	}
	return Document{
		ID: path, Title: filepath.Base(path), Content: content, Source: path, Pages: pages,
		Metadata: map[string]string{"source": path, "extension": ext},
	}, nil
}

func loadPDF(path string) (string, error) {
	pages, err := loadPDFPages(path)
	return joinDocumentPages(pages), err
}

func loadPDFPages(path string) ([]DocumentPage, error) {
	policy := normalizeDocumentSecurityPolicy(DocumentSecurityPolicy{})
	ctx, cancel := context.WithTimeout(context.Background(), policy.ParseTimeout)
	defer cancel()
	return loadPDFPagesContext(ctx, path, policy)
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

// loadPDFOCR renders image-only PDF pages and sends each page to Tesseract.
// The binaries are intentionally discovered at runtime so deployments can
// choose their own OCR installation (and tests can provide a fake executable).
func loadPDFOCR(path string) (string, error) {
	pages, err := loadPDFOCRPages(path)
	return joinDocumentPages(pages), err
}

func loadPDFOCRPages(path string) ([]DocumentPage, error) {
	policy := normalizeDocumentSecurityPolicy(DocumentSecurityPolicy{})
	ctx, cancel := context.WithTimeout(context.Background(), policy.ParseTimeout)
	defer cancel()
	return loadPDFOCRPagesContext(ctx, path, policy)
}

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

func loadLegacyOffice(path string) (string, error) {
	policy := normalizeDocumentSecurityPolicy(DocumentSecurityPolicy{})
	ctx, cancel := context.WithTimeout(context.Background(), policy.ParseTimeout)
	defer cancel()
	return loadLegacyOfficeContext(ctx, path, policy)
}

func loadLegacyOfficeContext(ctx context.Context, path string, policy DocumentSecurityPolicy) (string, error) {
	soffice, err := exec.LookPath("soffice")
	if err != nil {
		return "", fmt.Errorf("legacy Office parsing requires LibreOffice/soffice")
	}
	dir, err := os.MkdirTemp("", "cortexgo-office-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	if err := runCommand(ctx, soffice, "--headless", "--convert-to", "txt:Text", "--outdir", dir, path); err != nil {
		return "", fmt.Errorf("convert legacy Office file: %w", err)
	}
	out := filepath.Join(dir, strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))+".txt")
	b, err := readFileLimited(ctx, out, policy.MaxExtractedTextSize)
	if err != nil {
		return "", fmt.Errorf("read converted text: %w", err)
	}
	return strings.TrimSpace(string(b)), nil
}

func runCommand(ctx context.Context, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	output := &limitedOutput{limit: 1 << 20}
	cmd.Stdout = output
	cmd.Stderr = output
	if err := cmd.Run(); err != nil {
		if output.exceeded {
			return ErrDocumentTooLarge
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return documentContextError(ctxErr)
		}
		msg := strings.TrimSpace(output.String())
		if msg != "" {
			return fmt.Errorf("%w: %s", err, msg)
		}
		return err
	}
	return nil
}
func runCommandOutput(ctx context.Context, limit int64, name string, args ...string) ([]byte, error) {
	if limit <= 0 {
		return nil, ErrDocumentTooLarge
	}
	cmd := exec.CommandContext(ctx, name, args...)
	output := &limitedOutput{limit: limit}
	cmd.Stdout = output
	cmd.Stderr = &limitedOutput{limit: 1 << 20}
	if err := cmd.Run(); err != nil {
		if output.exceeded {
			return nil, ErrDocumentTooLarge
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, documentContextError(ctxErr)
		}
		return nil, err
	}
	return append([]byte(nil), output.Bytes()...), nil
}

type limitedOutput struct {
	bytes.Buffer
	limit    int64
	exceeded bool
}

func (w *limitedOutput) Write(data []byte) (int, error) {
	remaining := w.limit - int64(w.Len())
	if remaining <= 0 {
		w.exceeded = true
		return 0, ErrDocumentTooLarge
	}
	if int64(len(data)) > remaining {
		data = data[:remaining]
		w.exceeded = true
	}
	written, err := w.Buffer.Write(data)
	if w.exceeded && err == nil {
		err = ErrDocumentTooLarge
	}
	return written, err
}

func readFileLimited(ctx context.Context, path string, limit int64) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	var data bytes.Buffer
	buffer := make([]byte, 32*1024)
	for int64(data.Len()) <= limit {
		if err := contextError(ctx); err != nil {
			return nil, documentContextError(err)
		}
		read, readErr := file.Read(buffer)
		if read > 0 {
			remaining := limit + 1 - int64(data.Len())
			if int64(read) > remaining {
				read = int(remaining)
			}
			_, _ = data.Write(buffer[:read])
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return nil, readErr
		}
	}
	if int64(data.Len()) > limit {
		return nil, ErrDocumentTooLarge
	}
	return data.Bytes(), nil
}

func zipXML(ctx context.Context, path, name string, out any, policy DocumentSecurityPolicy) error {
	if err := contextError(ctx); err != nil {
		return documentContextError(err)
	}
	z, e := zip.OpenReader(path)
	if e != nil {
		return e
	}
	defer z.Close()
	for _, f := range z.File {
		if f.Name == name {
			contents, e := readZipEntryLimited(f, policy.MaxArchiveEntrySize)
			if e != nil {
				return e
			}
			return xml.NewDecoder(bytes.NewReader(contents)).Decode(out)
		}
	}
	return fmt.Errorf("entry %q not found", name)
}
func loadDOCX(path string) (string, error) {
	policy := normalizeDocumentSecurityPolicy(DocumentSecurityPolicy{})
	ctx, cancel := context.WithTimeout(context.Background(), policy.ParseTimeout)
	defer cancel()
	return loadDOCXContext(ctx, path, policy)
}

func loadDOCXContext(ctx context.Context, path string, policy DocumentSecurityPolicy) (string, error) {
	z, e := zip.OpenReader(path)
	if e != nil {
		return "", e
	}
	defer z.Close()
	for _, f := range z.File {
		if f.Name != "word/document.xml" {
			continue
		}
		contents, e := readZipEntryLimited(f, policy.MaxArchiveEntrySize)
		if e != nil {
			return "", e
		}
		d := xml.NewDecoder(bytes.NewReader(contents))
		var parts []string
		var cur strings.Builder
		for {
			if err := contextError(ctx); err != nil {
				return "", documentContextError(err)
			}
			t, e := d.Token()
			if e == io.EOF {
				break
			}
			if e != nil {
				return "", e
			}
			s, ok := t.(xml.StartElement)
			if !ok {
				continue
			}
			if s.Name.Local == "p" && cur.Len() > 0 {
				parts = append(parts, strings.TrimSpace(cur.String()))
				cur.Reset()
			}
			if s.Name.Local == "t" {
				var v string
				if e = d.DecodeElement(&v, &s); e != nil {
					return "", e
				}
				cur.WriteString(v)
			}
		}
		if cur.Len() > 0 {
			parts = append(parts, strings.TrimSpace(cur.String()))
		}
		return strings.Join(parts, "\n"), nil
	}
	return "", fmt.Errorf("entry %q not found", "word/document.xml")
}

type xmlText struct {
	Text string `xml:",chardata"`
}
type sharedStrings struct {
	Items []struct {
		Texts []xmlText `xml:"http://schemas.openxmlformats.org/spreadsheetml/2006/main t"`
	} `xml:"http://schemas.openxmlformats.org/spreadsheetml/2006/main si"`
}
type xlsxCell struct {
	Type   string    `xml:"t,attr"`
	Value  string    `xml:"http://schemas.openxmlformats.org/spreadsheetml/2006/main v"`
	Inline []xmlText `xml:"http://schemas.openxmlformats.org/spreadsheetml/2006/main is>t"`
}
type xlsxRow struct {
	Cells []xlsxCell `xml:"http://schemas.openxmlformats.org/spreadsheetml/2006/main c"`
}
type xlsxSheet struct {
	Rows []xlsxRow `xml:"http://schemas.openxmlformats.org/spreadsheetml/2006/main sheetData>row"`
}

func loadXLSX(path string) (string, error) {
	policy := normalizeDocumentSecurityPolicy(DocumentSecurityPolicy{})
	ctx, cancel := context.WithTimeout(context.Background(), policy.ParseTimeout)
	defer cancel()
	return loadXLSXContext(ctx, path, policy)
}

func loadXLSXContext(ctx context.Context, path string, policy DocumentSecurityPolicy) (string, error) {
	var ss sharedStrings
	_ = zipXML(ctx, path, "xl/sharedStrings.xml", &ss, policy)
	shared := make([]string, len(ss.Items))
	for i, x := range ss.Items {
		for _, t := range x.Texts {
			shared[i] += t.Text
		}
	}
	z, e := zip.OpenReader(path)
	if e != nil {
		return "", e
	}
	defer z.Close()
	var names []string
	for _, f := range z.File {
		if strings.HasPrefix(f.Name, "xl/worksheets/sheet") && strings.HasSuffix(f.Name, ".xml") {
			names = append(names, f.Name)
		}
	}
	sortNumberedEntries(names, "xl/worksheets/sheet", ".xml")
	var out []string
	for _, n := range names {
		if err := contextError(ctx); err != nil {
			return "", documentContextError(err)
		}
		var s xlsxSheet
		if e := zipXML(ctx, path, n, &s, policy); e != nil {
			return "", e
		}
		var rows []string
		for _, r := range s.Rows {
			v := make([]string, len(r.Cells))
			for i, c := range r.Cells {
				x := c.Value
				if c.Type == "s" {
					var j int
					if _, e := fmt.Sscan(x, &j); e == nil && j >= 0 && j < len(shared) {
						x = shared[j]
					}
				}
				for _, t := range c.Inline {
					x += t.Text
				}
				v[i] = x
			}
			rows = append(rows, strings.Join(v, "\t"))
		}
		out = append(out, strings.Join(rows, "\n"))
	}
	return strings.Join(out, "\n\n"), nil
}

type pptxSlide struct {
	Texts []xmlText `xml:"http://schemas.openxmlformats.org/drawingml/2006/main t"`
}

func loadPPTX(path string) (string, error) {
	policy := normalizeDocumentSecurityPolicy(DocumentSecurityPolicy{})
	ctx, cancel := context.WithTimeout(context.Background(), policy.ParseTimeout)
	defer cancel()
	return loadPPTXContext(ctx, path, policy)
}

func loadPPTXContext(ctx context.Context, path string, policy DocumentSecurityPolicy) (string, error) {
	z, e := zip.OpenReader(path)
	if e != nil {
		return "", e
	}
	defer z.Close()
	var n []string
	for _, f := range z.File {
		if strings.HasPrefix(f.Name, "ppt/slides/slide") && strings.HasSuffix(f.Name, ".xml") {
			n = append(n, f.Name)
		}
	}
	sortNumberedEntries(n, "ppt/slides/slide", ".xml")
	var out []string
	for _, x := range n {
		if err := contextError(ctx); err != nil {
			return "", documentContextError(err)
		}
		var s pptxSlide
		if e := zipXML(ctx, path, x, &s, policy); e != nil {
			return "", e
		}
		v := make([]string, len(s.Texts))
		for i, t := range s.Texts {
			v[i] = t.Text
		}
		out = append(out, strings.Join(v, " "))
	}
	return strings.Join(out, "\n"), nil
}

// sortNumberedEntries orders archive entries such as slide2.xml before
// slide10.xml. Plain lexical order would put slide10 first and scramble the
// reading order of decks and workbooks with ten or more parts.
func sortNumberedEntries(names []string, prefix, suffix string) {
	number := func(name string) int {
		n, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(name, prefix), suffix))
		if err != nil {
			return -1
		}
		return n
	}
	sort.SliceStable(names, func(i, j int) bool {
		left, right := number(names[i]), number(names[j])
		if left != right {
			return left < right
		}
		return names[i] < names[j]
	})
}

var htmlTagPattern = regexp.MustCompile(`(?s)<[^>]*>`)

func stripHTML(content string) string {
	content = htmlTagPattern.ReplaceAllString(content, " ")
	content = html.UnescapeString(content)
	return strings.Join(strings.Fields(content), " ")
}
