package internal

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode"

	"github.com/mark3labs/mcp-go/mcp"
)

// maxImageBytes caps one raster image (PNG, JPG, GIF) read from disk or base64.
const maxImageBytes = 20 << 20

// maxImportBytes caps the image bytes one import_image call sends to the plugin.
const maxImportBytes = 64 << 20

// importSharedKeys are import_image params that apply to every item unless the
// item sets its own.
var importSharedKeys = []string{"width", "height", "scaleMode", "colorVariable", "colorVariableId", "color", "link"}

var (
	svgTagRe        = regexp.MustCompile(`(?i)<svg[\s>/]`)
	dataURLPrefixRe = regexp.MustCompile(`^data:[^,]*,`)
)

// imageAsset is one image source, read and typed by its content.
type imageAsset struct {
	format string // PNG, JPG, GIF or SVG
	data   []byte // raster bytes, or SVG markup
}

// sniffImageFormat names the format of b from its content: PNG, JPG, GIF, WEBP,
// SVG, or "" when unrecognised. File extensions are not trusted.
func sniffImageFormat(b []byte) string {
	switch {
	case bytes.HasPrefix(b, []byte("\x89PNG\r\n\x1a\n")):
		return "PNG"
	case bytes.HasPrefix(b, []byte{0xFF, 0xD8, 0xFF}):
		return "JPG"
	case bytes.HasPrefix(b, []byte("GIF87a")), bytes.HasPrefix(b, []byte("GIF89a")):
		return "GIF"
	case len(b) >= 12 && string(b[:4]) == "RIFF" && string(b[8:12]) == "WEBP":
		return "WEBP"
	}
	text := bytes.TrimLeftFunc(bytes.TrimPrefix(b, []byte("\xEF\xBB\xBF")), unicode.IsSpace)
	if bytes.HasPrefix(text, []byte("<")) && svgTagRe.Match(text) {
		return "SVG"
	}
	return ""
}

// classifyImage types b and enforces the size cap for its kind.
func classifyImage(b []byte) (imageAsset, error) {
	switch format := sniffImageFormat(b); format {
	case "PNG", "JPG", "GIF":
		if len(b) > maxImageBytes {
			return imageAsset{}, fmt.Errorf("%s is %d bytes, max %d", format, len(b), maxImageBytes)
		}
		return imageAsset{format: format, data: b}, nil
	case "SVG":
		if len(b) > maxSVGBytes {
			return imageAsset{}, fmt.Errorf("SVG is %d bytes, max %d", len(b), maxSVGBytes)
		}
		return imageAsset{format: format, data: b}, nil
	case "WEBP":
		return imageAsset{}, errors.New("WebP is not supported by Figma: convert it to PNG or JPG")
	default:
		return imageAsset{}, errors.New("not a PNG, JPG, GIF or SVG image")
	}
}

// decodeImageData decodes base64 image data, with or without a data: URL prefix.
func decodeImageData(s string) ([]byte, error) {
	s = dataURLPrefixRe.ReplaceAllString(strings.TrimSpace(s), "")
	s = strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, s)
	if b, err := base64.StdEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	if b, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(s, "=")); err == nil {
		return b, nil
	}
	return nil, errors.New("imageData is not valid base64 (pass SVG markup as svg)")
}

// readImageSource reads the one source an item names (path, imageData or svg)
// and types it by content.
func readImageSource(src map[string]any, workDir string) (imageAsset, error) {
	path, _ := src["path"].(string)
	data, _ := src["imageData"].(string)
	svg, _ := src["svg"].(string)
	given := 0
	for _, s := range []string{path, data, svg} {
		if s != "" {
			given++
		}
	}
	if given != 1 {
		return imageAsset{}, errors.New("pass exactly one of path, imageData or svg")
	}
	switch {
	case svg != "":
		if sniffImageFormat([]byte(svg)) != "SVG" {
			return imageAsset{}, errors.New("svg must contain an <svg> element")
		}
		return classifyImage([]byte(svg))
	case path != "":
		if workDir == "" {
			return imageAsset{}, errors.New("cannot determine working directory")
		}
		b, err := readWorkFile(path, workDir, maxImageBytes)
		if err != nil {
			return imageAsset{}, err
		}
		return classifyImage(b)
	default:
		b, err := decodeImageData(data)
		if err != nil {
			return imageAsset{}, err
		}
		return classifyImage(b)
	}
}

// readRasterSource reads a path or imageData for an image fill, which cannot be SVG.
func readRasterSource(args map[string]any) (string, error) {
	path, _ := args["path"].(string)
	data, _ := args["imageData"].(string)
	if (path == "") == (data == "") {
		return "", errors.New("pass exactly one of path or imageData")
	}
	workDir, _ := os.Getwd()
	asset, err := readImageSource(map[string]any{"path": path, "imageData": data}, workDir)
	if err != nil {
		return "", err
	}
	if asset.format == "SVG" {
		return "", errors.New("an SVG cannot be an image fill: import it as vectors with import_image")
	}
	return base64.StdEncoding.EncodeToString(asset.data), nil
}

// importImageItems returns the items of an import_image call; without items,
// the top-level path/imageData/svg is the one item.
func importImageItems(args map[string]any) []map[string]any {
	raw, _ := args["items"].([]any)
	if len(raw) == 0 {
		return []map[string]any{args}
	}
	items := make([]map[string]any, len(raw))
	for i, r := range raw {
		items[i], _ = r.(map[string]any)
		if items[i] == nil {
			items[i] = map[string]any{}
		}
	}
	return items
}

// buildImportItem turns one import_image item into the plugin's form: kind
// "image" with base64 imageData, or kind "svg" with cleaned markup.
func buildImportItem(index int, item, shared map[string]any, workDir string, sent *int) (map[string]any, error) {
	asset, err := readImageSource(item, workDir)
	if err != nil {
		return nil, err
	}
	if *sent+len(asset.data) > maxImportBytes {
		return nil, fmt.Errorf("the call would send more than %d bytes of images: import the rest in another call", maxImportBytes)
	}
	out := map[string]any{"index": index}
	for _, key := range []string{"name", "x", "y"} {
		if v, ok := item[key]; ok && v != nil && v != "" {
			out[key] = v
		}
	}
	for _, key := range importSharedKeys {
		if v, ok := item[key]; ok && v != nil && v != "" {
			out[key] = v
		} else if v, ok := shared[key]; ok && v != nil && v != "" {
			out[key] = v
		}
	}
	if _, named := out["name"]; !named {
		if path, _ := item["path"].(string); path != "" {
			out["name"] = strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
		}
	}
	if asset.format == "SVG" {
		out["kind"] = "svg"
		out["svg"] = cleanSVG(string(asset.data))
		delete(out, "scaleMode")
	} else {
		out["kind"] = "image"
		out["imageData"] = base64.StdEncoding.EncodeToString(asset.data)
		for _, key := range []string{"colorVariable", "colorVariableId", "color", "link"} {
			delete(out, key)
		}
	}
	if msg := validateImportItem(out); msg != "" {
		return nil, errors.New(msg)
	}
	*sent += len(asset.data)
	return out, nil
}

// executeImportImage reads and types every item, sends the valid ones to the
// plugin in one request, and reports every item's result in input order.
func executeImportImage(ctx context.Context, node *Node, args map[string]any) (*mcp.CallToolResult, error) {
	parentID, _ := args["parentId"].(string)
	parentID = NormalizeNodeID(parentID)
	if parentID != "" && !ValidNodeID(parentID) {
		return mcp.NewToolResultError(fmt.Sprintf("parentId must use colon format e.g. 4029:12345, got: %s", parentID)), nil
	}
	workDir, _ := os.Getwd()
	items := importImageItems(args)
	send := make([]any, 0, len(items))
	var failed []any
	sent := 0
	for i, item := range items {
		out, err := buildImportItem(i, item, args, workDir, &sent)
		if err != nil {
			failed = append(failed, map[string]any{"index": i, "error": err.Error()})
			continue
		}
		send = append(send, out)
	}
	data := map[string]any{}
	if len(send) > 0 {
		params := map[string]any{"items": send}
		if parentID != "" {
			params["parentId"] = parentID
		}
		resp, err := node.Send(ctx, "import_image", nil, params)
		if err != nil || resp.Error != "" {
			return renderResponse(resp, err)
		}
		if m, ok := resp.Data.(map[string]any); ok {
			data = m
		}
	}
	return renderImportResults(data, failed, len(items))
}

// renderImportResults merges the server-side failures into the plugin's
// results by index. A call where every item failed is a tool error.
func renderImportResults(data map[string]any, failed []any, total int) (*mcp.CallToolResult, error) {
	results, _ := data["results"].([]any)
	results = append(results, failed...)
	sort.SliceStable(results, func(a, b int) bool { return resultIndex(results[a]) < resultIndex(results[b]) })
	errs := 0
	var lastErr string
	for _, r := range results {
		if m, _ := r.(map[string]any); m != nil {
			if e, ok := m["error"].(string); ok {
				errs++
				lastErr = e
			}
		}
	}
	data["results"] = results
	if errs > 0 {
		data["failed"] = errs
	}
	text, err := json.Marshal(data)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("marshal response: %v", err)), nil
	}
	if errs == total && errs > 0 {
		if total == 1 {
			return mcp.NewToolResultError(lastErr), nil
		}
		return mcp.NewToolResultError(string(text)), nil
	}
	return mcp.NewToolResultText(string(text)), nil
}

func resultIndex(r any) float64 {
	m, _ := r.(map[string]any)
	switch v := m["index"].(type) {
	case int:
		return float64(v)
	case float64:
		return v
	}
	return -1
}

// validateImportItem checks one import_image item in the plugin's form.
func validateImportItem(m map[string]any) string {
	switch m["kind"] {
	case "image":
		if d, _ := m["imageData"].(string); d == "" {
			return "imageData (base64) is required"
		}
		if sm, ok := m["scaleMode"].(string); ok && sm != "" {
			switch sm {
			case "FILL", "FIT", "CROP", "TILE":
			default:
				return fmt.Sprintf("scaleMode must be FILL, FIT, CROP, or TILE, got: %s", sm)
			}
		}
	case "svg":
		svg, _ := m["svg"].(string)
		if !strings.Contains(svg, "<svg") {
			return "svg must contain an <svg> element"
		}
		if len(svg) > maxSVGBytes {
			return fmt.Sprintf("svg is %d bytes, max %d", len(svg), maxSVGBytes)
		}
		if msg := validateSVGColour(m); msg != "" {
			return msg
		}
	default:
		return fmt.Sprintf("kind must be image or svg, got: %v", m["kind"])
	}
	for _, key := range []string{"width", "height"} {
		if v, ok := m[key].(float64); ok && v <= 0 {
			return fmt.Sprintf("%s must be greater than 0", key)
		}
	}
	return ""
}
