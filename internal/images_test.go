package internal

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
)

var (
	pngBytes  = []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")
	jpgBytes  = []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10}
	gifBytes  = []byte("GIF89a\x01\x00\x01\x00")
	webpBytes = []byte("RIFF\x24\x00\x00\x00WEBPVP8 ")
)

// newImportNode returns a follower Node whose leader stub records the
// forwarded request and answers like the plugin: one result per item, by index.
func newImportNode(t *testing.T) (*Node, *RPCRequest) {
	t.Helper()
	captured := &RPCRequest{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(captured) //nolint:errcheck
		items, _ := captured.Params["items"].([]any)
		results := []any{}
		for _, it := range items {
			m, _ := it.(map[string]any)
			results = append(results, map[string]any{"index": m["index"], "kind": m["kind"], "id": fmt.Sprintf("9:%v", m["index"])})
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(RPCResponse{Data: map[string]any{"results": results}}) //nolint:errcheck
	}))
	t.Cleanup(srv.Close)
	return &Node{role: RoleFollower, follower: NewFollower(srv.URL)}, captured
}

func writeFiles(t *testing.T, dir string, files map[string][]byte) {
	t.Helper()
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func resultText(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	if len(res.Content) != 1 {
		t.Fatalf("want one content block, got %+v", res.Content)
	}
	text, ok := res.Content[0].(mcp.TextContent)
	if !ok {
		t.Fatalf("want text content, got %+v", res.Content[0])
	}
	return text.Text
}

// ── sniffing and decoding ─────────────────────────────────────────────────────

func TestSniffImageFormat(t *testing.T) {
	cases := map[string][]byte{
		"PNG":  pngBytes,
		"JPG":  jpgBytes,
		"GIF":  gifBytes,
		"WEBP": webpBytes,
		"SVG":  []byte("\xEF\xBB\xBF\n  <?xml version=\"1.0\"?><svg xmlns=\"http://www.w3.org/2000/svg\"/>"),
		"":     []byte("hello <svg> in prose"),
	}
	for want, b := range cases {
		if got := sniffImageFormat(b); got != want {
			t.Errorf("sniffImageFormat(%q) = %q, want %q", b, got, want)
		}
	}
	for _, svg := range []string{"<svg/>", "<SVG viewBox='0 0 1 1'></SVG>", "<!-- x --><svg>"} {
		if got := sniffImageFormat([]byte(svg)); got != "SVG" {
			t.Errorf("sniffImageFormat(%q) = %q, want SVG", svg, got)
		}
	}
	if got := sniffImageFormat([]byte("<svgfoo/>")); got != "" {
		t.Errorf("<svgfoo/> sniffed as %q", got)
	}
}

func TestDecodeImageData(t *testing.T) {
	std := base64.StdEncoding.EncodeToString(pngBytes)
	for _, in := range []string{
		std,
		"data:image/png;base64," + std,
		strings.TrimRight(std, "="),
		std[:8] + "\n" + std[8:],
	} {
		got, err := decodeImageData(in)
		if err != nil || string(got) != string(pngBytes) {
			t.Errorf("decodeImageData(%q) = %q, %v", in, got, err)
		}
	}
	if _, err := decodeImageData("<svg/>"); err == nil || !strings.Contains(err.Error(), "svg") {
		t.Errorf("markup passed as imageData should point to svg, got %v", err)
	}
}

func TestReadImageSource(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string][]byte{"a.png": pngBytes, "b.svg": []byte("<svg/>"), "c.webp": webpBytes, "d.txt": []byte("hi")})
	for src, want := range map[string]string{"a.png": "PNG", "b.svg": "SVG"} {
		asset, err := readImageSource(map[string]any{"path": src}, dir)
		if err != nil || asset.format != want {
			t.Errorf("%s: got %q, %v", src, asset.format, err)
		}
	}
	for _, src := range []map[string]any{
		{},
		{"path": "a.png", "svg": "<svg/>"},
		{"path": "c.webp"},
		{"path": "d.txt"},
		{"path": "../a.png"},
		{"svg": "not markup"},
		{"imageData": base64.StdEncoding.EncodeToString([]byte("plain text"))},
	} {
		if _, err := readImageSource(src, dir); err == nil {
			t.Errorf("readImageSource(%v): expected error", src)
		}
	}
	if _, err := readImageSource(map[string]any{"path": "c.webp"}, dir); err == nil || !strings.Contains(err.Error(), "WebP") {
		t.Errorf("WebP error should name the format, got %v", err)
	}
}

// ── import_image ──────────────────────────────────────────────────────────────

func TestImportImage_RoutesEachItemByContent(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	writeFiles(t, dir, map[string][]byte{
		"hero.jpg":      jpgBytes,
		"logo.svg":      []byte("<!-- exported --><svg onload=\"x()\"><script>x()</script><path d=\"M0 0\"/></svg>"),
		"disguised.png": []byte("<svg><rect/></svg>"),
		"photo.webp":    webpBytes,
	})
	node, got := newImportNode(t)
	res, err := executeImportImage(context.Background(), node, map[string]any{
		"parentId":      "1-2",
		"width":         24.0,
		"scaleMode":     "FIT",
		"colorVariable": "icon/primary",
		"items": []any{
			map[string]any{"path": "hero.jpg", "width": 320.0, "x": 10.0},
			map[string]any{"path": "logo.svg"},
			map[string]any{"path": "disguised.png", "name": "Mark", "colorVariable": "brand/primary"},
			map[string]any{"path": "photo.webp"},
			map[string]any{"path": "missing.png"},
		},
	})
	if err != nil || res.IsError {
		t.Fatalf("unexpected error: %v %+v", err, res)
	}
	if got.Tool != "import_image" || got.Params["parentId"] != "1:2" {
		t.Fatalf("tool=%q params=%v", got.Tool, got.Params)
	}
	if msg := ValidateRPC("import_image", nil, got.Params); msg != "" {
		t.Errorf("forwarded params fail validation: %s", msg)
	}
	items, _ := got.Params["items"].([]any)
	if len(items) != 3 {
		t.Fatalf("want 3 items sent, got %d: %v", len(items), items)
	}
	hero, logo, mark := items[0].(map[string]any), items[1].(map[string]any), items[2].(map[string]any)

	if hero["kind"] != "image" || hero["name"] != "hero" || hero["width"] != 320.0 || hero["x"] != 10.0 || hero["scaleMode"] != "FIT" || hero["index"] != 0.0 {
		t.Errorf("raster item wrong: %v", hero)
	}
	if hero["imageData"] != base64.StdEncoding.EncodeToString(jpgBytes) {
		t.Errorf("raster item should carry the file as base64: %v", hero["imageData"])
	}
	if _, has := hero["colorVariable"]; has {
		t.Errorf("raster item should not carry colour params: %v", hero)
	}

	if logo["kind"] != "svg" || logo["name"] != "logo" || logo["width"] != 24.0 || logo["colorVariable"] != "icon/primary" || logo["index"] != 1.0 {
		t.Errorf("vector item wrong: %v", logo)
	}
	if svg, _ := logo["svg"].(string); strings.Contains(svg, "script") || strings.Contains(svg, "onload") || strings.Contains(svg, "<!--") {
		t.Errorf("SVG should be cleaned: %s", svg)
	}
	if _, has := logo["scaleMode"]; has {
		t.Errorf("vector item should not carry scaleMode: %v", logo)
	}

	if mark["kind"] != "svg" || mark["name"] != "Mark" || mark["colorVariable"] != "brand/primary" {
		t.Errorf("an SVG named .png should still import as vectors with its own colour: %v", mark)
	}

	var out struct {
		Results []map[string]any `json:"results"`
		Failed  int              `json:"failed"`
	}
	if err := json.Unmarshal([]byte(resultText(t, res)), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Results) != 5 || out.Failed != 2 {
		t.Fatalf("want 5 results with 2 failed, got %+v", out)
	}
	for i, r := range out.Results {
		if r["index"] != float64(i) {
			t.Errorf("results out of order: %v", out.Results)
		}
	}
	if e, _ := out.Results[3]["error"].(string); !strings.Contains(e, "WebP") {
		t.Errorf("webp result: %v", out.Results[3])
	}
	if e, _ := out.Results[4]["error"].(string); !strings.Contains(e, "cannot read") {
		t.Errorf("missing file result: %v", out.Results[4])
	}
}

func TestImportImage_SingleForm(t *testing.T) {
	node, got := newImportNode(t)
	res, _ := executeImportImage(context.Background(), node, map[string]any{
		"imageData": "data:image/gif;base64," + base64.StdEncoding.EncodeToString(gifBytes),
		"name":      "Spinner", "x": 4.0, "y": 8.0, "height": 32.0,
	})
	if res.IsError {
		t.Fatalf("unexpected error: %s", resultText(t, res))
	}
	items, _ := got.Params["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("want one item, got %v", got.Params)
	}
	item := items[0].(map[string]any)
	if item["kind"] != "image" || item["name"] != "Spinner" || item["x"] != 4.0 || item["y"] != 8.0 || item["height"] != 32.0 {
		t.Errorf("single item wrong: %v", item)
	}

	node, got = newImportNode(t)
	executeImportImage(context.Background(), node, map[string]any{"svg": "<svg><path/></svg>", "color": "#112233"}) //nolint:errcheck
	items, _ = got.Params["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["kind"] != "svg" || items[0].(map[string]any)["color"] != "#112233" {
		t.Errorf("single svg item wrong: %v", got.Params)
	}
}

func TestImportImage_NothingImportable(t *testing.T) {
	t.Chdir(t.TempDir())
	node, got := newImportNode(t)

	res, _ := executeImportImage(context.Background(), node, map[string]any{"path": "missing.png"})
	if !res.IsError || !strings.Contains(resultText(t, res), "cannot read") {
		t.Errorf("one failed item should be a plain tool error: %+v", res)
	}

	res, _ = executeImportImage(context.Background(), node, map[string]any{"items": []any{
		map[string]any{"path": "a.png"},
		map[string]any{"svg": "<svg/>", "color": "red"},
	}})
	if !res.IsError || !strings.Contains(resultText(t, res), "color must be #RRGGBB") {
		t.Errorf("all-failed batch should be a tool error listing each item: %+v", res)
	}
	if got.Tool != "" {
		t.Errorf("nothing should be sent to the plugin, got %q", got.Tool)
	}

	res, _ = executeImportImage(context.Background(), node, map[string]any{"svg": "<svg/>", "parentId": "page"})
	if !res.IsError || !strings.Contains(resultText(t, res), "parentId") {
		t.Errorf("bad parentId should be rejected: %+v", res)
	}
}

func TestValidateRPC_ImportImageItems(t *testing.T) {
	ok := map[string]any{"items": []any{
		map[string]any{"kind": "image", "imageData": "AAAA", "scaleMode": "TILE"},
		map[string]any{"kind": "svg", "svg": "<svg/>", "colorVariable": "icon/primary"},
	}}
	if msg := ValidateRPC("import_image", nil, ok); msg != "" {
		t.Errorf("valid params rejected: %s", msg)
	}
	for i, p := range []map[string]any{
		nil,
		{"items": []any{}},
		{"items": []any{map[string]any{"kind": "image", "imageData": "AAAA"}}, "parentId": "bad"},
		{"items": []any{map[string]any{"kind": "image"}}},
		{"items": []any{map[string]any{"kind": "image", "imageData": "AAAA", "scaleMode": "STRETCH"}}},
		{"items": []any{map[string]any{"kind": "image", "imageData": "AAAA", "width": 0.0}}},
		{"items": []any{map[string]any{"kind": "svg", "svg": "<path/>"}}},
		{"items": []any{map[string]any{"kind": "svg", "svg": "<svg/>", "color": "#FFF", "colorVariableId": "VariableID:1:1"}}},
		{"items": []any{map[string]any{"kind": "pdf"}}},
	} {
		if msg := ValidateRPC("import_image", nil, p); msg == "" {
			t.Errorf("case %d: expected rejection for %v", i, p)
		}
	}
}

// ── set_image_fill ────────────────────────────────────────────────────────────

func TestSetImageFill_Path(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	writeFiles(t, dir, map[string][]byte{"photo.png": pngBytes, "logo.svg": []byte("<svg/>")})
	s, got := newCapturingServer(t)

	callTool(t, s, "set_image_fill", map[string]any{"nodeIds": []string{"1:1"}, "path": "photo.png"})
	if got.Tool != "set_image_fill" || got.Params["imageData"] != base64.StdEncoding.EncodeToString(pngBytes) {
		t.Errorf("tool=%q params=%v", got.Tool, got.Params)
	}

	*got = RPCRequest{}
	for _, args := range []map[string]any{
		{"nodeIds": []string{"1:1"}, "path": "logo.svg"},
		{"nodeIds": []string{"1:1"}, "path": "photo.png", "imageData": "AAAA"},
		{"nodeIds": []string{"1:1"}},
	} {
		callTool(t, s, "set_image_fill", args)
		if got.Tool != "" {
			t.Errorf("%v should be rejected before reaching the plugin", args)
		}
	}
	if _, err := readRasterSource(map[string]any{"path": "logo.svg"}); err == nil || !strings.Contains(err.Error(), "import_image") {
		t.Errorf("SVG fill error should point to import_image, got %v", err)
	}
}
