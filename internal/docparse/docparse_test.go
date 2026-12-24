package docparse

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xuri/excelize/v2"
)

func TestSanitiseUploadFilename(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"report.pdf", "report.pdf"},
		{"../evil\\name.txt", ".._evil_name.txt"},
		{"  hello   world.md ", "hello world.md"},
		{"CON.txt", "_CON.txt"},
		{"com1", "_com1"},
		{"a\x00b\nc.txt", "abc.txt"},
		{"   ", ""},
		{"file.", "file"},
	}
	for _, tc := range cases {
		if got := SanitiseUploadFilename(tc.in); got != tc.want {
			t.Errorf("SanitiseUploadFilename(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	longName := strings.Repeat("a", 250) + ".txt"
	got := SanitiseUploadFilename(longName)
	if len([]rune(got)) != 200 || !strings.HasSuffix(got, ".txt") {
		t.Fatalf("long name length = %d, value=%q", len([]rune(got)), got[len(got)-10:])
	}
}

func TestChunkText(t *testing.T) {
	if got := ChunkText("", 10, 2); len(got) != 0 {
		t.Fatalf("empty text = %#v", got)
	}
	if got := ChunkText("short text", 50, 10); len(got) != 1 || got[0] != "short text" {
		t.Fatalf("short text = %#v", got)
	}
	text := strings.Repeat("0123456789", 12) // 120 chars
	chunks := ChunkText(text, 50, 10)
	if len(chunks) < 2 {
		t.Fatalf("chunks = %#v", chunks)
	}
	for _, chunk := range chunks {
		if len([]rune(chunk)) > 50 {
			t.Fatalf("chunk too long: %d", len([]rune(chunk)))
		}
	}
	// Overlap >= size must still terminate and return chunks.
	immediate := ChunkText(text, 20, 100)
	if len(immediate) == 0 {
		t.Fatalf("overlap>=size returned no chunks")
	}
	// Unicode is sliced by runes, not bytes.
	unicodeText := strings.Repeat("中文内容测试", 20)
	unicodeChunks := ChunkText(unicodeText, 30, 5)
	for _, chunk := range unicodeChunks {
		if len([]rune(chunk)) > 30 {
			t.Fatalf("unicode chunk rune len = %d", len([]rune(chunk)))
		}
	}
}

func writeTemp(t *testing.T, name string, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestParseTextAndHTML(t *testing.T) {
	parser := NewParser()
	path := writeTemp(t, "a.txt", append([]byte{0xEF, 0xBB, 0xBF}, []byte("hello world")...))
	text, err := parser.Parse(path, "txt")
	if err != nil || text != "hello world" {
		t.Fatalf("txt parse = %q, %v", text, err)
	}

	emptyPath := writeTemp(t, "empty.txt", nil)
	if _, err := parser.Parse(emptyPath, "txt"); err == nil || err.Error() != InvalidTextEmptyMessage {
		t.Fatalf("empty err = %v", err)
	}
	binaryPath := writeTemp(t, "bin.txt", []byte("abc\x00def"))
	if _, err := parser.Parse(binaryPath, "txt"); err == nil || err.Error() != InvalidTextBinaryMessage {
		t.Fatalf("binary err = %v", err)
	}
	controlPath := writeTemp(t, "ctl.txt", []byte("abc\x01def"))
	if _, err := parser.Parse(controlPath, "md"); err == nil || err.Error() != InvalidTextBinaryMessage {
		t.Fatalf("control err = %v", err)
	}
	invalidUTF8 := writeTemp(t, "bad.txt", []byte{0xff, 0xfe, 0xfd})
	if _, err := parser.Parse(invalidUTF8, "txt"); err == nil || err.Error() != InvalidTextEncodingMessage {
		t.Fatalf("encoding err = %v", err)
	}

	htmlPath := writeTemp(t, "page.html", []byte(`<html><head><style>.x{}</style><script>alert(1)</script></head><body><h1>Hello</h1><p>World <b>bold</b></p><noscript>ignored</noscript></body></html>`))
	htmlText, err := parser.Parse(htmlPath, "html")
	if err != nil {
		t.Fatalf("html parse: %v", err)
	}
	for _, want := range []string{"Hello", "World", "bold"} {
		if !strings.Contains(htmlText, want) {
			t.Errorf("html text missing %q: %q", want, htmlText)
		}
	}
	for _, bad := range []string{"alert", "ignored"} {
		if strings.Contains(htmlText, bad) {
			t.Errorf("html text should not contain %q: %q", bad, htmlText)
		}
	}

	if _, err := parser.Parse(path, "exe"); err == nil || !strings.Contains(err.Error(), "Unsupported") {
		t.Fatalf("unsupported err = %v", err)
	}
}

func buildDOCX(t *testing.T, documentXML string) string {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("word/document.xml")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(w, documentXML); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return writeTemp(t, "doc.docx", buf.Bytes())
}

func TestParseDOCX(t *testing.T) {
	parser := NewParser()
	xmlBody := `<?xml version="1.0" encoding="UTF-8"?>
<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">
<w:body>
<w:p><w:r><w:t>First</w:t></w:r><w:r><w:t xml:space="preserve"> paragraph</w:t></w:r></w:p>
<w:p><w:r><w:t>A</w:t><w:tab/><w:t>B</w:t><w:br/><w:t>C</w:t></w:r></w:p>
</w:body></w:document>`
	path := buildDOCX(t, xmlBody)
	text, err := parser.Parse(path, "docx")
	if err != nil {
		t.Fatalf("docx parse: %v", err)
	}
	if text != "First paragraph\nA\tB\nC" {
		t.Fatalf("docx text = %q", text)
	}

	badPath := writeTemp(t, "bad.docx", []byte("not a zip"))
	if _, err := parser.Parse(badPath, "docx"); err == nil || !strings.Contains(err.Error(), "not a valid .docx") {
		t.Fatalf("bad docx err = %v", err)
	}
	emptyPath := writeTemp(t, "empty.docx", nil)
	if _, err := parser.Parse(emptyPath, "docx"); err == nil || !strings.Contains(err.Error(), "not a valid .docx") {
		t.Fatalf("empty docx err = %v", err)
	}
}

func TestParseXLSX(t *testing.T) {
	parser := NewParser()
	f := excelize.NewFile()
	sheet := f.GetSheetName(0)
	if err := f.SetCellValue(sheet, "A1", "Name"); err != nil {
		t.Fatal(err)
	}
	if err := f.SetCellValue(sheet, "B1", "Age"); err != nil {
		t.Fatal(err)
	}
	if err := f.SetCellValue(sheet, "A2", "Alice"); err != nil {
		t.Fatal(err)
	}
	if err := f.SetCellValue(sheet, "B2", 30); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "book.xlsx")
	if err := f.SaveAs(path); err != nil {
		t.Fatal(err)
	}
	text, err := parser.Parse(path, "xlsx")
	if err != nil {
		t.Fatalf("xlsx parse: %v", err)
	}
	want := fmt.Sprintf("Sheet: %s\nName,Age\nAlice,30", sheet)
	if text != want {
		t.Fatalf("xlsx text = %q, want %q", text, want)
	}
}

func TestParsePDFRejectsMalformed(t *testing.T) {
	parser := NewParser()
	path := writeTemp(t, "bad.pdf", []byte("definitely not a pdf"))
	if _, err := parser.Parse(path, "pdf"); err == nil || !strings.Contains(err.Error(), "invalid pdf") {
		t.Fatalf("malformed pdf err = %v", err)
	}
}

func TestEmbedTextsBatchesAndOrders(t *testing.T) {
	var calls int
	var bodies []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/embeddings" {
			http.Error(w, "wrong path", http.StatusNotFound)
			return
		}
		if r.Header.Get("Authorization") != "Bearer key" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var body struct {
			Model string   `json:"model"`
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		calls++
		bodies = append(bodies, map[string]any{"model": body.Model, "input": body.Input})
		// Return data out of order with explicit indices.
		type item struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		}
		data := make([]item, 0, len(body.Input))
		for i := len(body.Input) - 1; i >= 0; i-- {
			value := float32(0)
			if len(body.Input) > 1 {
				value = float32(body.Input[i][0])
			} else {
				value = 99
			}
			data = append(data, item{Index: i, Embedding: []float32{value}})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer server.Close()

	texts := make([]string, 0, 33)
	for i := 0; i < 32; i++ {
		texts = append(texts, fmt.Sprintf("%c", 'A'+i))
	}
	texts = append(texts, "extra")
	vectors, err := EmbedTexts(context.Background(), texts, "m", server.URL, "key")
	if err != nil {
		t.Fatalf("EmbedTexts: %v", err)
	}
	if calls != 2 {
		t.Fatalf("calls = %d", calls)
	}
	if len(vectors) != 33 {
		t.Fatalf("vectors len = %d", len(vectors))
	}
	if vectors[0][0] != 'A' || vectors[31][0] != 'A'+31 {
		t.Fatalf("order not preserved: first=%v last=%v", vectors[0], vectors[31])
	}

	// Missing key -> error includes status and URL.
	_, err = EmbedTexts(context.Background(), []string{"x"}, "m", server.URL+"/", "bad")
	if err == nil || !strings.Contains(err.Error(), "401 Unauthorized from ") {
		t.Fatalf("status error = %v", err)
	}
}

func TestProbeEmbeddingAndDefaults(t *testing.T) {
	if got := DefaultEmbeddingBaseURL("jina", ""); got != "https://api.jina.ai/v1" {
		t.Fatalf("jina base = %q", got)
	}
	if got := DefaultEmbeddingBaseURL("siliconflow", ""); got != "https://api.siliconflow.cn/v1" {
		t.Fatalf("siliconflow base = %q", got)
	}
	if got := DefaultEmbeddingBaseURL("local", ""); got != "http://local-embed:80/v1" {
		t.Fatalf("local default base = %q", got)
	}
	if got := DefaultEmbeddingBaseURL("local", "http://tei:8080/v1"); got != "http://tei:8080/v1" {
		t.Fatalf("local custom base = %q", got)
	}
	if got := DefaultEmbeddingBaseURL("custom", ""); got != "" {
		t.Fatalf("custom base = %q", got)
	}

	var seenInput []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		seenInput = body.Input
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{{"index": 0, "embedding": []float32{1, 2, 3, 4}}},
		})
	}))
	defer server.Close()
	dim, err := ProbeEmbedding(context.Background(), "custom", "m", server.URL, "", "")
	if err != nil || dim != 4 {
		t.Fatalf("ProbeEmbedding = %d, %v", dim, err)
	}
	if len(seenInput) != 1 || seenInput[0] != "Basjoo embedding health check" {
		t.Fatalf("probe input = %v", seenInput)
	}
}
