// Package docparse extracts text from uploaded documents, chunks it for
// retrieval, and calls OpenAI-compatible embedding endpoints.
package docparse

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ledongthuc/pdf"
	"github.com/xuri/excelize/v2"
	"golang.org/x/net/html"
)

const (
	InvalidTextBinaryMessage   = "INVALID_TEXT_BINARY: file appears to be binary or unreadable text"
	InvalidTextEmptyMessage    = "INVALID_TEXT_EMPTY: no readable text content"
	InvalidTextEncodingMessage = "INVALID_TEXT_ENCODING: file is not valid UTF-8 text"

	EmbedBatchSize = 32

	maxUploadFilenameLength = 200
)

var allowedExtensions = map[string]bool{
	"txt":  true,
	"md":   true,
	"html": true,
	"pdf":  true,
	"docx": true,
	"xlsx": true,
}

var windowsReservedBasenames = map[string]bool{
	"CON": true, "PRN": true, "AUX": true, "NUL": true,
	"COM1": true, "COM2": true, "COM3": true, "COM4": true, "COM5": true,
	"COM6": true, "COM7": true, "COM8": true, "COM9": true,
	"LPT1": true, "LPT2": true, "LPT3": true, "LPT4": true, "LPT5": true,
	"LPT6": true, "LPT7": true, "LPT8": true, "LPT9": true,
}

// SanitiseUploadFilename is the exact port of sanitise_upload_filename: the
// single filename allowed to reach the DB row and the filesystem.
func SanitiseUploadFilename(name string) string {
	var cleanedBuilder strings.Builder
	for _, r := range name {
		if !unicode.IsPrint(r) {
			continue
		}
		if r == '/' || r == '\\' {
			cleanedBuilder.WriteRune('_')
			continue
		}
		cleanedBuilder.WriteRune(r)
	}
	cleaned := strings.Join(strings.Fields(cleanedBuilder.String()), " ")
	if cleaned == "" {
		return ""
	}

	stem := cleaned
	ext := ""
	if idx := strings.LastIndex(cleaned, "."); idx >= 0 {
		stem = cleaned[:idx]
		suffix := cleaned[idx+1:]
		if suffix != "" {
			ext = "." + suffix
		}
	}

	if windowsReservedBasenames[strings.ToUpper(strings.Trim(stem, " ."))] {
		stem = "_" + stem
	}

	limit := maxUploadFilenameLength - utf8.RuneCountInString(ext)
	if limit < 0 {
		limit = 0
	}
	stemRunes := []rune(stem)
	if len(stemRunes) > limit {
		stemRunes = stemRunes[:limit]
	}
	return string(stemRunes) + ext
}

// Parser parses supported document formats into plain text.
type Parser struct {
	MaxRetries int
}

// NewParser returns a Parser with the default retry count.
func NewParser() *Parser {
	return &Parser{MaxRetries: 2}
}

// Parse converts one stored document into plain text.
func (p *Parser) Parse(storagePath, fileType string) (string, error) {
	if _, err := os.Stat(storagePath); err != nil {
		return "", err
	}
	ext := strings.ToLower(strings.TrimLeft(fileType, "."))
	if !allowedExtensions[ext] {
		return "", fmt.Errorf("Unsupported: %s", ext)
	}
	switch ext {
	case "txt", "md":
		return parseReadableText(storagePath)
	case "html":
		return parseHTML(storagePath)
	case "pdf":
		return parsePDF(storagePath)
	case "docx":
		return parseDOCX(storagePath)
	case "xlsx":
		return parseXLSX(storagePath)
	default:
		return "", fmt.Errorf("Unhandled ext: %s", ext)
	}
}

// ParseWithRetry retries recoverable parse failures (default 2 attempts).
func (p *Parser) ParseWithRetry(storagePath, fileType string) (string, error) {
	attempts := 2
	if p != nil && p.MaxRetries > 0 {
		attempts = p.MaxRetries
	}
	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		text, err := p.Parse(storagePath, fileType)
		if err == nil {
			return text, nil
		}
		lastErr = err
		if isPermanentParseError(err) {
			return "", err
		}
	}
	if lastErr != nil {
		return "", lastErr
	}
	return "", fmt.Errorf("parse_with_retry: no attempts made")
}

func isPermanentParseError(err error) bool {
	if err == nil {
		return false
	}
	message := err.Error()
	return strings.Contains(message, "INVALID_TEXT_") ||
		strings.Contains(message, "not a valid .docx") ||
		strings.Contains(message, "invalid pdf")
}

func rejectBinaryBytes(raw []byte) error {
	if len(raw) == 0 {
		return fmt.Errorf(InvalidTextEmptyMessage)
	}
	for _, b := range raw {
		if b == 0 {
			return fmt.Errorf(InvalidTextBinaryMessage)
		}
		if b < 32 && b != '\t' && b != '\n' && b != '\f' && b != '\r' {
			return fmt.Errorf(InvalidTextBinaryMessage)
		}
	}
	return nil
}

func ensureReadableText(text string) error {
	if strings.TrimSpace(text) == "" {
		return fmt.Errorf(InvalidTextEmptyMessage)
	}
	suspicious := 0
	for _, r := range text {
		if r == '\t' || r == '\n' || r == '\r' || r == '\f' {
			continue
		}
		if unicode.In(r, unicode.Cc, unicode.Cs, unicode.Co, unicode.Cn) {
			suspicious++
		}
	}
	if suspicious > 0 {
		length := utf8.RuneCountInString(text)
		if length < 1 {
			length = 1
		}
		if float64(suspicious)/float64(length) > 0.02 {
			return fmt.Errorf(InvalidTextBinaryMessage)
		}
	}
	return nil
}

func parseReadableText(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("Failed to read text file: %w", err)
	}
	if len(raw) == 0 {
		return "", fmt.Errorf(InvalidTextEmptyMessage)
	}
	if err := rejectBinaryBytes(raw); err != nil {
		return "", err
	}
	if bytes.HasPrefix(raw, []byte{0xEF, 0xBB, 0xBF}) {
		raw = raw[3:]
	}
	if !utf8.Valid(raw) {
		return "", fmt.Errorf(InvalidTextEncodingMessage)
	}
	text := string(raw)
	if err := ensureReadableText(text); err != nil {
		return "", err
	}
	return text, nil
}

func parseHTML(path string) (string, error) {
	raw, err := parseReadableText(path)
	if err != nil {
		return "", err
	}
	doc, err := html.Parse(strings.NewReader(raw))
	if err != nil {
		return "", fmt.Errorf("Failed to parse HTML: %w", err)
	}
	parts := make([]string, 0)
	var walk func(node *html.Node)
	walk = func(node *html.Node) {
		if node == nil {
			return
		}
		if node.Type == html.ElementNode {
			switch strings.ToLower(node.Data) {
			case "script", "style", "noscript":
				return
			}
		}
		if node.Type == html.TextNode {
			text := strings.TrimSpace(node.Data)
			if text != "" {
				parts = append(parts, text)
			}
		}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(doc)
	text := strings.Join(parts, "\n")
	if err := ensureReadableText(text); err != nil {
		return "", err
	}
	return text, nil
}

func parsePDF(path string) (text string, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			text = ""
			err = fmt.Errorf("invalid pdf: %v", recovered)
		}
	}()

	file, reader, err := pdf.Open(path)
	if err != nil {
		return "", fmt.Errorf("invalid pdf: %w", err)
	}
	if file != nil {
		defer file.Close()
	}
	plainReader, err := reader.GetPlainText()
	if err != nil {
		return "", fmt.Errorf("invalid pdf: %w", err)
	}
	data, err := io.ReadAll(plainReader)
	if err != nil {
		return "", fmt.Errorf("invalid pdf: %w", err)
	}
	return string(data), nil
}

func parseDOCX(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if info.Size() == 0 {
		return "", fmt.Errorf("Cannot parse empty DOCX file: %s: not a valid .docx", path)
	}
	archive, err := zip.OpenReader(path)
	if err != nil {
		return "", fmt.Errorf("Failed to parse DOCX file: not a valid .docx: %w", err)
	}
	defer archive.Close()

	var documentXML *zip.File
	for _, file := range archive.File {
		if file.Name == "word/document.xml" {
			documentXML = file
			break
		}
	}
	if documentXML == nil {
		return "", fmt.Errorf("Failed to parse DOCX file: not a valid .docx: missing word/document.xml")
	}
	rc, err := documentXML.Open()
	if err != nil {
		return "", fmt.Errorf("Failed to parse DOCX file: not a valid .docx: %w", err)
	}
	defer rc.Close()
	data, err := io.ReadAll(rc)
	if err != nil {
		return "", fmt.Errorf("Failed to parse DOCX file: not a valid .docx: %w", err)
	}

	paragraphs := make([]string, 0)
	stack := make([]*strings.Builder, 0)
	inText := 0
	decoder := xml.NewDecoder(bytes.NewReader(data))
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", fmt.Errorf("Failed to parse DOCX file: not a valid .docx: %w", err)
		}
		switch typed := token.(type) {
		case xml.StartElement:
			switch typed.Name.Local {
			case "p":
				stack = append(stack, &strings.Builder{})
			case "t":
				inText++
			case "tab":
				if len(stack) > 0 {
					stack[len(stack)-1].WriteRune('\t')
				}
			case "br":
				if len(stack) > 0 {
					stack[len(stack)-1].WriteRune('\n')
				}
			}
		case xml.EndElement:
			switch typed.Name.Local {
			case "t":
				if inText > 0 {
					inText--
				}
			case "p":
				if len(stack) > 0 {
					builder := stack[len(stack)-1]
					stack = stack[:len(stack)-1]
					text := builder.String()
					if text != "" {
						paragraphs = append(paragraphs, text)
					}
				}
			}
		case xml.CharData:
			if inText > 0 && len(stack) > 0 {
				stack[len(stack)-1].WriteString(string(typed))
			}
		}
	}
	return strings.Join(paragraphs, "\n"), nil
}

func parseXLSX(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if info.Size() == 0 {
		return "", fmt.Errorf("Cannot parse empty XLSX file: %s", path)
	}
	file, err := excelize.OpenFile(path)
	if err != nil {
		return "", fmt.Errorf("Failed to parse XLSX file: %w", err)
	}
	defer file.Close()

	parts := make([]string, 0)
	for _, sheet := range file.GetSheetList() {
		rows, err := file.GetRows(sheet)
		if err != nil {
			return "", fmt.Errorf("Failed to parse XLSX file: %w", err)
		}
		rowLines := make([]string, 0, len(rows))
		for _, row := range rows {
			rowLines = append(rowLines, strings.Join(row, ","))
		}
		parts = append(parts, fmt.Sprintf("Sheet: %s\n%s", sheet, strings.Join(rowLines, "\n")))
	}
	return strings.Join(parts, "\n\n"), nil
}

// ChunkText mirrors Python's chunk_text with rune-based sliding windows.
func ChunkText(text string, chunkSize, chunkOverlap int) []string {
	if text == "" {
		return nil
	}
	if chunkSize <= 0 {
		return []string{text}
	}
	runes := []rune(text)
	if len(runes) <= chunkSize {
		return []string{text}
	}
	if chunkOverlap < 0 {
		chunkOverlap = 0
	}
	if chunkOverlap >= chunkSize {
		// Guarantee forward progress instead of looping forever.
		chunkOverlap = chunkSize - 1
	}

	chunks := make([]string, 0)
	start := 0
	for start < len(runes) {
		end := start + chunkSize
		if end > len(runes) {
			end = len(runes)
		}
		chunks = append(chunks, string(runes[start:end]))
		if end < len(runes) {
			start = end - chunkOverlap
			if start <= 0 && end-chunkOverlap <= 0 {
				start = 0
			}
		} else {
			start = end
		}
		// Defensive guard: overlap can never make the window stall.
		if end < len(runes) && start <= end-chunkSize && chunkSize > 0 {
			start = end - chunkSize + 1
		}
	}

	filtered := make([]string, 0, len(chunks))
	for _, chunk := range chunks {
		if utf8.RuneCountInString(strings.TrimSpace(chunk)) > 10 {
			filtered = append(filtered, chunk)
		}
	}
	return filtered
}
