package requestplugin

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"runtime"
	"strings"
	"sync"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/ojson"
	"github.com/MoeForge/moego/webp"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/requestpatch"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"golang.org/x/image/draw"
	"golang.org/x/image/riff"
	"golang.org/x/image/vp8"
	"golang.org/x/image/vp8l"
	_ "golang.org/x/image/webp"
	"golang.org/x/sync/semaphore"
)

// Limits of media.reencode.
const (
	maxReencodeBytes  = 20 << 20
	maxReencodePixels = 40_000_000
)

type imageReencodePool struct {
	slots  *semaphore.Weighted
	encode func(context.Context, inlineMedia, requestpatch.Effect) ([]requestpatch.Operation, *relaycommon.RequestPluginMediaChange, error)
}

// Read the process limit after startup has loaded .env.
var processImageEncoders = sync.OnceValue(func() *imageReencodePool {
	limit := common.GetEnvOrDefault("IMAGE_REENCODE_CONCURRENCY", 0)
	if limit <= 0 {
		limit = runtime.GOMAXPROCS(0)
	}
	return &imageReencodePool{slots: semaphore.NewWeighted(int64(limit)), encode: reencodeMedia}
})

// inlineMedia is one inline media string of a JSON body: a base64 data URL,
// or the data of a Claude base64 source, a Gemini inline data part or a chat
// input_audio part, whose mime type or audio format is a sibling member.
type inlineMedia struct {
	// path is the JSON Pointer of the media string.
	path string
	// mimePath is the JSON Pointer of the sibling mime type member; empty
	// for a data URL and for input_audio.
	mimePath string
	mime     string
	// data is the base64 payload.
	data string
	// filename is the sibling filename member of a chat or Responses file.
	filename string
	// audio marks input_audio data, whose format names its mime type.
	audio bool
	// The outbound hook and the encoder share the header read from data.
	format        string
	width, height int
}

// size is the decoded byte length of the payload.
func (m inlineMedia) size() int {
	return len(m.data)*3/4 - strings.Count(m.data[max(0, len(m.data)-2):], "=")
}

func (m inlineMedia) reader() io.Reader {
	return base64.NewDecoder(base64.StdEncoding, strings.NewReader(m.data))
}

func (m *inlineMedia) readImageHeader() {
	config, format, err := image.DecodeConfig(m.reader())
	if err == nil {
		m.format, m.width, m.height = format, config.Width, config.Height
	}
}

// scanMedia finds the inline media of a JSON body and returns the body with
// each media string replaced by "[media:N]", the view a stage hook reads.
func scanMedia(body []byte) ([]byte, []inlineMedia) {
	if !bytes.Contains(body, []byte("base64")) && !bytes.Contains(body, []byte("nlineData")) && !bytes.Contains(body, []byte("nline_data")) && !bytes.Contains(body, []byte("input_audio")) {
		return body, nil
	}
	var scan mediaScan
	scan.walk(ojson.ParseBytes(body), "", "")
	if len(scan.media) == 0 {
		return body, nil
	}

	view := make([]byte, 0, scan.viewSize)
	start := 0
	for _, replacement := range scan.replacements {
		view = appendCompactFragment(view, body[start:replacement.start], replacement.viewOffset-len(view))
		view = append(view, replacement.placeholder...)
		start = replacement.end
	}
	return appendCompactFragment(view, body[start:], scan.viewSize-len(view)), scan.media
}

type mediaReplacement struct {
	start, end  int // range of the quoted media string in the input
	viewOffset  int // start of the placeholder in the compact view
	placeholder string
}

type mediaScan struct {
	media        []inlineMedia
	replacements []mediaReplacement
	viewSize     int // compact JSON bytes, including placeholders
}

func (s *mediaScan) add(value ojson.Result, item inlineMedia) {
	placeholder := `"` + mediaRef(len(s.media)) + `"`
	s.replacements = append(s.replacements, mediaReplacement{
		start: value.Index, end: value.Index + len(value.Raw),
		viewOffset: s.viewSize, placeholder: placeholder,
	})
	s.viewSize += len(placeholder)
	s.media = append(s.media, item)
}

func (s *mediaScan) walk(value ojson.Result, pointer, key string) {
	switch {
	case value.IsObject():
		mimeMember := ""
		if value.Get("type").Str == "base64" && value.Get("media_type").Type == ojson.String {
			mimeMember = "media_type"
		} else if key == "inlineData" || key == "inline_data" {
			for _, name := range []string{"mimeType", "mime_type"} {
				if value.Get(name).Type == ojson.String {
					mimeMember = name
				}
			}
		} else if key == "input_audio" && value.Get("format").Type == ojson.String {
			mimeMember = "format"
		}
		s.viewSize++ // {
		first := true
		own := len(s.media)
		filename := ""
		value.ForEach(func(name, member ojson.Result) bool {
			if !first {
				s.viewSize++
			}
			first = false
			s.viewSize += len(name.Raw) + 1 // quoted key and colon
			memberPointer := pointer + "/" + escapePointer(name.String())
			if mimeMember != "" && name.String() == "data" && member.Type == ojson.String {
				item := inlineMedia{path: memberPointer, mimePath: pointer + "/" + mimeMember, mime: value.Get(mimeMember).Str, data: member.Str}
				if mimeMember == "format" {
					item.mimePath, item.mime, item.audio = "", "audio/"+strings.ToLower(item.mime), true
				}
				s.add(member, item)
				return true
			}
			if name.String() == "filename" && member.Type == ojson.String {
				filename = member.Str
			}
			s.walk(member, memberPointer, name.String())
			return true
		})
		s.viewSize++ // }
		// A file's name is a sibling of its data URL.
		for index := own; filename != "" && index < len(s.media); index++ {
			if item := &s.media[index]; strings.LastIndexByte(item.path, '/') == len(pointer) && strings.HasPrefix(item.path, pointer) {
				item.filename = filename
			}
		}
	case value.IsArray():
		s.viewSize++ // [
		index := 0
		value.ForEach(func(_, item ojson.Result) bool {
			if index > 0 {
				s.viewSize++
			}
			s.walk(item, fmt.Sprintf("%s/%d", pointer, index), "")
			index++
			return true
		})
		s.viewSize++ // ]
	case value.Type == ojson.String:
		if header, data, found := strings.Cut(value.Str, ","); found && strings.HasPrefix(header, "data:") && strings.HasSuffix(header, ";base64") {
			mime, _, _ := strings.Cut(strings.TrimPrefix(header, "data:"), ";")
			s.add(value, inlineMedia{path: pointer, mime: mime, data: data})
			return
		}
		s.viewSize += len(value.Raw)
	default:
		s.viewSize += len(value.Raw)
	}
}

// appendCompactFragment copies the JSON between two media strings. Both ends
// are outside string literals, even when the fragment spans several containers.
func appendCompactFragment(dst, raw []byte, compactSize int) []byte {
	if len(raw) == compactSize {
		return append(dst, raw...)
	}
	start := 0
	quoted := false
	for i := 0; i < len(raw); i++ {
		if quoted {
			next := bytes.IndexByte(raw[i:], '"')
			if next < 0 {
				break
			}
			i += next
			// An odd run of backslashes escapes this quote.
			backslashes := 0
			for j := i - 1; j >= 0 && raw[j] == '\\'; j-- {
				backslashes++
			}
			quoted = backslashes%2 != 0
			continue
		}
		switch raw[i] {
		case '"':
			quoted = true
		case ' ', '\t', '\n', '\r':
			dst = append(dst, raw[start:i]...)
			start = i + 1
		}
	}
	return append(dst, raw[start:]...)
}

func escapePointer(token string) string {
	return strings.ReplaceAll(strings.ReplaceAll(token, "~", "~0"), "/", "~1")
}

type mediaReencodeResult struct {
	ops    []requestpatch.Operation
	change *relaycommon.RequestPluginMediaChange
	err    error
}

// reencode returns one result per effect, in the order the plugin supplied.
// Each request waits for only its next image so other requests can take a turn.
func (p *imageReencodePool) reencode(ctx context.Context, media []inlineMedia, effects []requestpatch.Effect) []mediaReencodeResult {
	results := make([]mediaReencodeResult, len(effects))
	admission, stop := context.WithCancel(ctx)
	defer stop()
	var workers sync.WaitGroup
	for i, effect := range effects {
		item := media[effect.Media]
		if item.size() > maxReencodeBytes {
			continue
		}
		if err := p.slots.Acquire(admission, 1); err != nil {
			results[i].err = err
			break
		}
		result := &results[i]
		encode := func() {
			defer func() {
				if recover() != nil {
					result.err = fmt.Errorf("media %s cannot be encoded", item.path)
				}
				if result.err != nil {
					// Stop admitting work. Earlier images finish so their errors
					// are still reported in effect order.
					stop()
				}
				p.slots.Release(1)
			}()
			result.ops, result.change, result.err = p.encode(ctx, item, effect)
		}
		if i == len(effects)-1 {
			encode()
		} else {
			workers.Go(encode)
		}
	}
	workers.Wait()
	return results
}

// decodeImage returns the image and its original file size. Animated GIFs
// and images over the pixel limit are skipped before decoding pixels.
func (m inlineMedia) decodeImage(ctx context.Context, effect requestpatch.Effect) (image.Image, int, error) {
	if m.format == "" {
		m.readImageHeader()
	}
	overLimit := int64(m.width)*int64(m.height) > maxReencodePixels
	streamPNG := m.format == "png" && effect.Format == "webp" && effect.MaxSide == 0
	var raw []byte
	var size int
	var err error
	if streamPNG || overLimit || m.format == "" {
		// A PNG decoder stops at IEND. Check the entire Base64 string,
		// including trailing input, and count the actual file bytes.
		size, err = base64.StdEncoding.ValidateString(m.data)
	} else {
		raw, err = base64.StdEncoding.DecodeString(m.data)
		size = len(raw)
	}
	if err != nil {
		return nil, 0, fmt.Errorf("media %s is not valid base64", m.path)
	}
	if m.format == "" {
		return nil, 0, fmt.Errorf("media %s is not a jpeg, png, gif or webp image", m.path)
	}
	if overLimit || m.format == "gif" && gifAnimated(raw) {
		return nil, 0, nil
	}
	// With a VP8X chunk the size read above is the canvas the chunk declares,
	// while the decoder decodes the frame at its own size: the two must agree
	// for the pixel bound to hold.
	if m.format == "webp" {
		if width, height, err := webpFrameSize(raw); err != nil || width != m.width || height != m.height {
			return nil, 0, fmt.Errorf("media %s cannot be decoded", m.path)
		}
	}
	if err = ctx.Err(); err != nil {
		return nil, 0, err
	}
	var img image.Image
	if streamPNG {
		img, err = png.Decode(m.reader())
	} else {
		img, _, err = image.Decode(bytes.NewReader(raw))
	}
	if err != nil {
		return nil, 0, fmt.Errorf("media %s cannot be decoded", m.path)
	}
	return img, size, nil
}

var errImageNotSmaller = errors.New("re-encoded image is not smaller")

type smallerImageWriter struct {
	dst          *bytes.Buffer
	originalSize int
}

func (w smallerImageWriter) Write(p []byte) (int, error) {
	if len(p) >= w.originalSize-w.dst.Len() {
		return 0, errImageNotSmaller
	}
	return w.dst.Write(p)
}

// reencodeMedia returns the patch and log entry only when the encoded
// image is smaller than the original.
func reencodeMedia(ctx context.Context, item inlineMedia, effect requestpatch.Effect) ([]requestpatch.Operation, *relaycommon.RequestPluginMediaChange, error) {
	img, originalSize, err := item.decodeImage(ctx, effect)
	if err != nil || img == nil {
		return nil, nil, err
	}
	bounds := img.Bounds()
	if longest := max(bounds.Dx(), bounds.Dy()); effect.MaxSide > 0 && longest > effect.MaxSide {
		width := max(1, bounds.Dx()*effect.MaxSide/longest)
		height := max(1, bounds.Dy()*effect.MaxSide/longest)
		scaled := image.NewNRGBA(image.Rect(0, 0, width, height))
		draw.CatmullRom.Scale(scaled, scaled.Bounds(), img, bounds, draw.Src, nil)
		img = scaled
	}
	target := effect.Format
	transparent := false
	if target == "auto" || target == "jpeg" {
		opaque, known := img.(interface{ Opaque() bool })
		transparent = !known || !opaque.Opaque()
	}
	if target == "auto" {
		target = "jpeg"
		if transparent {
			target = "png"
		}
	}
	if err = ctx.Err(); err != nil {
		return nil, nil, err
	}
	var encoded bytes.Buffer
	switch target {
	case "jpeg":
		if transparent {
			canvas := image.NewRGBA(img.Bounds())
			draw.Draw(canvas, canvas.Bounds(), image.White, image.Point{}, draw.Src)
			draw.Draw(canvas, canvas.Bounds(), img, img.Bounds().Min, draw.Over)
			img = canvas
		}
		quality := effect.Quality
		if quality == 0 {
			quality = jpeg.DefaultQuality
		}
		err = jpeg.Encode(&encoded, img, &jpeg.Options{Quality: quality})
	case "png":
		err = png.Encode(&encoded, img)
	case "webp":
		err = webp.Encode(smallerImageWriter{dst: &encoded, originalSize: originalSize}, img)
		if errors.Is(err, errImageNotSmaller) {
			return nil, nil, nil
		}
	default:
		return nil, nil, fmt.Errorf("format %q is not supported", effect.Format)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("media %s cannot be encoded as %s", item.path, target)
	}
	if encoded.Len() >= originalSize {
		return nil, nil, nil
	}

	mime := "image/" + target
	var value []byte
	if item.mimePath == "" {
		value, err = common.Marshal(base64.EncodeDataURL(mime, encoded.Bytes()))
	} else {
		value, err = common.Marshal(encoded.Bytes())
	}
	if err != nil {
		return nil, nil, err
	}
	ops := []requestpatch.Operation{{Op: "replace", Path: item.path, Value: value}}
	if item.mimePath != "" {
		mimeValue, err := common.Marshal(mime)
		if err != nil {
			return nil, nil, err
		}
		ops = append(ops, requestpatch.Operation{Op: "replace", Path: item.mimePath, Value: mimeValue})
	}
	return ops, &relaycommon.RequestPluginMediaChange{
		From:     relaycommon.RequestPluginMediaForm{Mime: item.mime, Bytes: originalSize},
		To:       relaycommon.RequestPluginMediaForm{Mime: mime, Bytes: encoded.Len()},
		Lossless: target != "jpeg",
	}, nil
}

// webpFrameSize reads the size of a WebP image's frame from the header of
// its first VP8 or VP8L chunk.
func webpFrameSize(data []byte) (int, int, error) {
	_, chunks, err := riff.NewReader(bytes.NewReader(data))
	if err != nil {
		return 0, 0, err
	}
	for {
		id, length, chunk, err := chunks.Next()
		if err != nil {
			return 0, 0, err
		}
		switch id {
		case riff.FourCC{'V', 'P', '8', ' '}:
			decoder := vp8.NewDecoder()
			decoder.Init(chunk, int(length))
			header, err := decoder.DecodeFrameHeader()
			return header.Width, header.Height, err
		case riff.FourCC{'V', 'P', '8', 'L'}:
			config, err := vp8l.DecodeConfig(chunk)
			return config.Width, config.Height, err
		}
	}
}

// gifAnimated reports a GIF with more than one image. It walks the block
// structure without decoding any pixels.
func gifAnimated(data []byte) bool {
	if len(data) < 13 {
		return false
	}
	position := 13
	if data[10]&0x80 != 0 {
		position += 3 << (data[10]&7 + 1)
	}
	frames := 0
	for position < len(data) {
		switch data[position] {
		case 0x21: // extension: introducer and label, then data sub-blocks
			position += 2
		case 0x2C: // image descriptor
			if frames++; frames > 1 {
				return true
			}
			if position+10 > len(data) {
				return false
			}
			flags := data[position+9]
			position += 10
			if flags&0x80 != 0 {
				position += 3 << (flags&7 + 1)
			}
			position++ // LZW minimum code size
		default: // trailer
			return false
		}
		for position < len(data) && data[position] != 0 {
			position += int(data[position]) + 1
		}
		position++
	}
	return false
}
