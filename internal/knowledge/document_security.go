package knowledge

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var (
	ErrDocumentPath              = errors.New("knowledge: unsafe document path")
	ErrDocumentTooLarge          = errors.New("knowledge: document exceeds size limit")
	ErrDocumentMIME              = errors.New("knowledge: document MIME type mismatch")
	ErrArchiveBomb               = errors.New("knowledge: unsafe document archive")
	ErrExternalDocumentReference = errors.New("knowledge: external document reference")
	ErrDocumentParseTimeout      = errors.New("knowledge: document parsing timed out")
)

type DocumentSecurityPolicy struct {
	AllowedRoots            []string
	MaxFileSize             int64
	MaxExtractedTextSize    int64
	MaxArchiveEntries       int
	MaxArchiveEntrySize     int64
	MaxArchiveExpandedSize  int64
	MaxCompressionRatio     float64
	ParseTimeout            time.Duration
	AllowExternalReferences bool
}

func DefaultDocumentSecurityPolicy() DocumentSecurityPolicy {
	root, err := os.Getwd()
	if err != nil {
		root = "."
	}
	return DocumentSecurityPolicy{
		AllowedRoots: []string{root}, MaxFileSize: 50 << 20, MaxExtractedTextSize: 20 << 20,
		MaxArchiveEntries: 10_000, MaxArchiveEntrySize: 50 << 20,
		MaxArchiveExpandedSize: 200 << 20, MaxCompressionRatio: 100,
		ParseTimeout: 30 * time.Second,
	}
}

func normalizeDocumentSecurityPolicy(policy DocumentSecurityPolicy) DocumentSecurityPolicy {
	defaults := DefaultDocumentSecurityPolicy()
	if len(policy.AllowedRoots) == 0 {
		policy.AllowedRoots = defaults.AllowedRoots
	}
	if policy.MaxFileSize <= 0 {
		policy.MaxFileSize = defaults.MaxFileSize
	}
	if policy.MaxExtractedTextSize <= 0 {
		policy.MaxExtractedTextSize = defaults.MaxExtractedTextSize
	}
	if policy.MaxArchiveEntries <= 0 {
		policy.MaxArchiveEntries = defaults.MaxArchiveEntries
	}
	if policy.MaxArchiveEntrySize <= 0 {
		policy.MaxArchiveEntrySize = defaults.MaxArchiveEntrySize
	}
	if policy.MaxArchiveExpandedSize <= 0 {
		policy.MaxArchiveExpandedSize = defaults.MaxArchiveExpandedSize
	}
	if policy.MaxCompressionRatio <= 0 {
		policy.MaxCompressionRatio = defaults.MaxCompressionRatio
	}
	if policy.ParseTimeout <= 0 {
		policy.ParseTimeout = defaults.ParseTimeout
	}
	return policy
}

func validateDocumentFile(path string, policy DocumentSecurityPolicy) (string, string, error) {
	if strings.TrimSpace(path) == "" {
		return "", "", fmt.Errorf("%w: path is required", ErrDocumentPath)
	}
	info, err := os.Lstat(path)
	if err != nil {
		return "", "", err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return "", "", fmt.Errorf("%w: only regular non-symlink files are allowed", ErrDocumentPath)
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", "", fmt.Errorf("%w: %v", ErrDocumentPath, err)
	}
	resolved, err = filepath.Abs(resolved)
	if err != nil {
		return "", "", fmt.Errorf("%w: %v", ErrDocumentPath, err)
	}
	allowed := false
	for _, root := range policy.AllowedRoots {
		rootPath, rootErr := filepath.Abs(root)
		if rootErr != nil {
			continue
		}
		if evaluated, evaluateErr := filepath.EvalSymlinks(rootPath); evaluateErr == nil {
			rootPath = evaluated
		}
		relative, relErr := filepath.Rel(rootPath, resolved)
		if relErr == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			allowed = true
			break
		}
	}
	if !allowed {
		return "", "", fmt.Errorf("%w: file is outside allowed roots", ErrDocumentPath)
	}
	if info.Size() > policy.MaxFileSize {
		return "", "", fmt.Errorf("%w: %d bytes exceeds %d", ErrDocumentTooLarge, info.Size(), policy.MaxFileSize)
	}
	extension := strings.ToLower(filepath.Ext(resolved))
	if _, ok := allowedDocumentMIMEs[extension]; !ok {
		return "", "", fmt.Errorf("knowledge: unsupported file extension %q", extension)
	}
	file, err := os.Open(resolved)
	if err != nil {
		return "", "", err
	}
	defer file.Close()
	header := make([]byte, 512)
	read, readErr := io.ReadFull(file, header)
	if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
		return "", "", readErr
	}
	mimeType := strings.Split(http.DetectContentType(header[:read]), ";")[0]
	if !allowedDocumentMIMEs[extension][mimeType] {
		return "", "", fmt.Errorf("%w: extension %s does not allow %s", ErrDocumentMIME, extension, mimeType)
	}
	return resolved, extension, nil
}

var allowedDocumentMIMEs = map[string]map[string]bool{
	".txt":      {"text/plain": true},
	".md":       {"text/plain": true},
	".markdown": {"text/plain": true},
	".html":     {"text/html": true, "text/plain": true},
	".htm":      {"text/html": true, "text/plain": true},
	".pdf":      {"application/pdf": true},
	".docx":     {"application/zip": true},
	".xlsx":     {"application/zip": true},
	".pptx":     {"application/zip": true},
	".doc":      {"application/octet-stream": true},
	".xls":      {"application/octet-stream": true},
	".ppt":      {"application/octet-stream": true},
}

var externalReferencePattern = regexp.MustCompile(`(?i)(?:https?:|file:|ftp:|//)[^\s"'<>]+`)
var htmlExternalReferencePattern = regexp.MustCompile(`(?i)(?:href|src)\s*=\s*["']\s*(?:https?:|file:|ftp:|//)`)

func validateDocumentArchive(ctx context.Context, path string, policy DocumentSecurityPolicy) error {
	reader, err := zip.OpenReader(path)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrArchiveBomb, err)
	}
	defer reader.Close()
	if len(reader.File) > policy.MaxArchiveEntries {
		return fmt.Errorf("%w: %d entries exceeds %d", ErrArchiveBomb, len(reader.File), policy.MaxArchiveEntries)
	}
	var expanded uint64
	for _, entry := range reader.File {
		if err := contextError(ctx); err != nil {
			return documentContextError(err)
		}
		clean := filepath.Clean(filepath.FromSlash(entry.Name))
		if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
			return fmt.Errorf("%w: unsafe entry path %q", ErrArchiveBomb, entry.Name)
		}
		if entry.Flags&1 != 0 {
			return fmt.Errorf("%w: encrypted entry %q", ErrArchiveBomb, entry.Name)
		}
		uncompressed := entry.UncompressedSize64
		compressed := entry.CompressedSize64
		if uncompressed > uint64(policy.MaxArchiveEntrySize) {
			return fmt.Errorf("%w: entry %q exceeds expanded size limit", ErrArchiveBomb, entry.Name)
		}
		if expanded > ^uint64(0)-uncompressed {
			return fmt.Errorf("%w: expanded size overflow", ErrArchiveBomb)
		}
		expanded += uncompressed
		if expanded > uint64(policy.MaxArchiveExpandedSize) {
			return fmt.Errorf("%w: expanded data exceeds limit", ErrArchiveBomb)
		}
		if uncompressed > 0 && float64(uncompressed)/float64(maxUint64(compressed, 1)) > policy.MaxCompressionRatio {
			return fmt.Errorf("%w: entry %q exceeds compression ratio", ErrArchiveBomb, entry.Name)
		}
		if !policy.AllowExternalReferences && strings.HasSuffix(strings.ToLower(entry.Name), ".rels") {
			contents, readErr := readZipEntryLimited(entry, policy.MaxArchiveEntrySize)
			if readErr != nil {
				return readErr
			}
			if externalReferencePattern.Match(contents) || bytesContainFold(contents, []byte(`TargetMode="External"`)) {
				return fmt.Errorf("%w: archive entry %q", ErrExternalDocumentReference, entry.Name)
			}
		}
	}
	return nil
}

func readZipEntryLimited(entry *zip.File, limit int64) ([]byte, error) {
	reader, err := entry.Open()
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	contents, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(contents)) > limit {
		return nil, fmt.Errorf("%w: entry %q exceeds read limit", ErrArchiveBomb, entry.Name)
	}
	return contents, nil
}

func bytesContainFold(contents, pattern []byte) bool {
	return strings.Contains(strings.ToLower(string(contents)), strings.ToLower(string(pattern)))
}

func maxUint64(left, right uint64) uint64 {
	if left > right {
		return left
	}
	return right
}

func documentContextError(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w: %v", ErrDocumentParseTimeout, err)
	}
	return err
}
