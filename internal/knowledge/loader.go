package knowledge

import (
	"bytes"
	"context"
	"fmt"
	"html"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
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

var htmlTagPattern = regexp.MustCompile(`(?s)<[^>]*>`)

func stripHTML(content string) string {
	content = htmlTagPattern.ReplaceAllString(content, " ")
	content = html.UnescapeString(content)
	return strings.Join(strings.Fields(content), " ")
}
