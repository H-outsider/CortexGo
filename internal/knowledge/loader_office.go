package knowledge

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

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
