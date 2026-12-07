package plugin

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"image/png"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
	xdraw "golang.org/x/image/draw"
	// Registers the WebP decoder with image.Decode, so WebP crops are cut
	// from real pixels instead of repeating the full frame.
	_ "golang.org/x/image/webp"
)

// Text roles a multimodal configuration indexes beside title and body: the
// caption and metadata Parts that describe an image are its lexical and
// semantic text.
var imageTextRoles = map[string]bool{"caption": true, "metadata": true}

const (
	maxJointEditorialWords = 120
	maxJointTitleRunes     = 300
	maxJointEditorialRunes = 2048
	maxJointFactWords      = 60
	maxJointPersons        = 8
	maxJointKeywords       = 12
)

// reLeadingWireTag matches generic leading ALL-CAPS wire/slug prefixes such as
// "FILES - ", "ARCHIVE - ", "HANDOUT — ", or "FILE PHOTO - " purely by shape
// (no source or agency names).
var reLeadingWireTag = regexp.MustCompile(`^[\p{Lu}][\p{Lu}0-9/ ]{1,38}[\p{Lu}0-9]\s+[-–—]{1,2}\s+`)

type imageCropSpec struct {
	label               string
	x, y, width, height float64
}

// quads70Crops are the four 70%x70% overlapping corner crops emitted when
// image_crop_mode is "quads_70" for cropped Image-to-Image retrieval.
var quads70Crops = []imageCropSpec{
	{label: "visual_crop_tl", x: 0.0, y: 0.0, width: 0.70, height: 0.70},
	{label: "visual_crop_tr", x: 0.30, y: 0.0, width: 0.70, height: 0.70},
	{label: "visual_crop_bl", x: 0.0, y: 0.30, width: 0.70, height: 0.70},
	{label: "visual_crop_br", x: 0.30, y: 0.30, width: 0.70, height: 0.70},
}

type imageSegmentSpec struct {
	bp      quivrplugin.IngestBlobPart
	segment quivrplugin.Segment
	crop    *imageCropSpec
	text    string
}

// indexableParts returns the Parts packing reads. With images enabled, the
// caption and metadata Parts are indexed as body text; keys and offsets are
// unchanged, so segments still address the original Parts.
func (c configuration) indexableParts(parts []quivrplugin.IngestPart) []quivrplugin.IngestPart {
	if !c.EnableImages {
		return parts
	}
	out := make([]quivrplugin.IngestPart, len(parts))
	for n, part := range parts {
		if imageTextRoles[part.Role] {
			part.Role = "body"
		}
		out[n] = part
	}
	return out
}

// imageParts lists the Blob Parts the model embeds, in request order. The
// choice depends only on what the request declares (media type and size),
// never on the bytes, so a segments-only call and an embedding call cut the
// Version into the same segments.
func (c configuration) imageParts(blobs []quivrplugin.IngestBlobPart) []quivrplugin.IngestBlobPart {
	if !c.EnableImages {
		return nil
	}
	var out []quivrplugin.IngestBlobPart
	for _, bp := range blobs {
		if imageMediaTypes[bp.MediaType] && bp.SizeBytes > 0 && bp.SizeBytes <= maxImageBytes {
			out = append(out, bp)
		}
	}
	return out
}

// imageSegment is the full-frame visual segment of one image Blob Part, with
// the Part's intrinsic size when the engine sends it. The engine reads that
// size from the published Version, and both stages of this paged plugin run
// after publication, so they answer the same segment.
func imageSegment(bp quivrplugin.IngestBlobPart) quivrplugin.Segment {
	return imageRegionSegment(bp, 0, 0, 1, 1, "")
}

func imageRegionSegment(bp quivrplugin.IngestBlobPart, x, y, width, height float64, label string) quivrplugin.Segment {
	region := &quivrplugin.ImageRegion{
		CoordinateSystem: "normalized_bbox",
		X:                x,
		Y:                y,
		Width:            width,
		Height:           height,
		Label:            label,
	}
	if bp.Width > 0 && bp.Height > 0 {
		region.ImageWidth, region.ImageHeight = bp.Width, bp.Height
	}
	return quivrplugin.Segment{PartKey: bp.Key, Modality: "image", Region: region, Vectors: map[string][]float32{}}
}

// imageSegmentSpecs deterministically builds all visual segments for the
// eligible image Blob Parts from configuration, Parts, and Blob metadata only
// (never reading Blob bytes), guaranteeing Stage-1 / Stage-2 segment parity.
func (c configuration) imageSegmentSpecs(parts []quivrplugin.IngestPart, images []quivrplugin.IngestBlobPart) []imageSegmentSpec {
	if len(images) == 0 {
		return nil
	}
	jointText := ""
	if c.EmitJointImageVector {
		jointText = buildJointImageText(parts)
	}
	perImage := 1
	if c.ImageCropMode == "quads_70" {
		perImage += len(quads70Crops)
	}
	if jointText != "" {
		perImage++
	}
	specs := make([]imageSegmentSpec, 0, len(images)*perImage)
	for _, bp := range images {
		specs = append(specs, imageSegmentSpec{
			bp:      bp,
			segment: imageSegment(bp),
		})
		if c.ImageCropMode == "quads_70" {
			for idx := range quads70Crops {
				crop := quads70Crops[idx]
				specs = append(specs, imageSegmentSpec{
					bp:      bp,
					segment: imageRegionSegment(bp, crop.x, crop.y, crop.width, crop.height, crop.label),
					crop:    &crop,
				})
			}
		}
		if jointText != "" {
			specs = append(specs, imageSegmentSpec{
				bp:      bp,
				segment: imageRegionSegment(bp, 0, 0, 1, 1, "joint"),
				text:    jointText,
			})
		}
	}
	return specs
}

// stripLeadingWireTags removes up to three generic leading ALL-CAPS wire tags
// (e.g. "FILES - ", "ARCHIVE - ", "HANDOUT - ") and generic wire datelines
// using shape-based rules without naming any agency or customer.
func stripLeadingWireTags(raw string) string {
	s := strings.Join(strings.Fields(strings.ReplaceAll(raw, "\x00", "")), " ")
	if s == "" {
		return ""
	}
	for range 3 {
		stripped := reLeadingWireTag.ReplaceAllString(s, "")
		stripped = strings.TrimSpace(stripped)
		if stripped == s || stripped == "" {
			break
		}
		s = stripped
	}
	if stripped := strings.TrimSpace(reWireDateline.ReplaceAllString(s, "")); stripped != "" {
		s = stripped
	}
	return s
}

func truncateJointWords(s string, maxWords, maxRunes int) string {
	words := strings.Fields(s)
	if len(words) > maxWords {
		words = words[:maxWords]
	}
	out := strings.Join(words, " ")
	if utf8.RuneCountInString(out) <= maxRunes {
		return out
	}
	runes := []rune(out)
	return strings.TrimSpace(string(runes[:maxRunes]))
}

// Labelled lines of a metadata Part. Facts describe what the image shows and
// join the caption in the joint text, in this order; fallbacks stand in for a
// missing title or caption Part; every other known label (attribution and
// camera/exposure facts) never reaches a joint vector. Unlabelled lines are
// free editorial text.
var (
	jointFactLabels = []struct{ label, out string }{
		{"Persons", "Persons"}, {"Keywords", "Keywords"}, {"Location", "Location"}, {"Captured", "Date"},
	}
	jointIgnoredLabels    = map[string]bool{"Creator": true, "Credit": true, "Source": true, "Copyright": true, "Camera": true, "Lens": true, "Exposure": true, "Image": true}
	jointListLimits       = map[string]int{"Persons": maxJointPersons, "Keywords": maxJointKeywords}
	reJointDatePrefix     = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}`)
	reJointMetadataLabel  = regexp.MustCompile(`^([A-Z][a-z]+): (.+)$`)
	jointKnownFactByLabel = func() map[string]bool {
		m := map[string]bool{}
		for _, f := range jointFactLabels {
			m[f.label] = true
		}
		return m
	}()
)

// buildJointImageText builds the paired text payload for a joint image+text
// EmbeddingGemma 2 vector: the title, then the caption followed by the
// compact facts of the metadata Part (persons shown, keywords, location and
// capture date). The facts are budgeted first, so a long caption is cut
// before them and never pushes them out. Returns "" when the Record carries
// no editorial text, so a photo with only camera facts gets no joint vector.
func buildJointImageText(parts []quivrplugin.IngestPart) string {
	var titles, captions, freeText, captionFallbacks []string
	titleFallbacks := map[string]string{}
	facts := map[string][]string{}
	for _, part := range parts {
		switch part.Role {
		case "title":
			titles = appendUniqueText(titles, stripLeadingWireTags(part.Text))
		case "caption":
			captions = appendUniqueText(captions, stripLeadingWireTags(part.Text))
		case "metadata":
			for _, line := range strings.Split(part.Text, "\n") {
				line = strings.TrimSpace(line)
				m := reJointMetadataLabel.FindStringSubmatch(line)
				switch {
				case line == "":
				case m == nil:
					freeText = appendUniqueText(freeText, stripLeadingWireTags(line))
				case jointKnownFactByLabel[m[1]]:
					facts[m[1]] = append(facts[m[1]], strings.TrimSpace(m[2]))
				case m[1] == "Headline" || m[1] == "Title":
					if _, seen := titleFallbacks[m[1]]; !seen {
						titleFallbacks[m[1]] = stripLeadingWireTags(m[2])
					}
				case m[1] == "Caption":
					captionFallbacks = appendUniqueText(captionFallbacks, stripLeadingWireTags(m[2]))
				case jointIgnoredLabels[m[1]]:
				default:
					freeText = appendUniqueText(freeText, stripLeadingWireTags(line))
				}
			}
		}
	}
	if len(titles) == 0 {
		// The headline, else the title, as the normalizer's title Part.
		titles = appendUniqueText(nil, cmp.Or(titleFallbacks["Headline"], titleFallbacks["Title"]))
	}
	if len(captions) == 0 {
		captions = captionFallbacks
	}
	title := strings.TrimSpace(strings.Join(titles, " "))
	// A caption or free text that only repeats the title or a caption adds
	// nothing.
	var body []string
	for _, v := range append(captions, freeText...) {
		if !strings.EqualFold(v, title) {
			body = appendUniqueText(body, v)
		}
	}
	caption := strings.TrimSpace(strings.Join(body, " "))
	tail := jointFacts(facts)
	if title == "" && caption == "" && tail == "" {
		return ""
	}
	if title == "" {
		title = "none"
	} else if utf8.RuneCountInString(title) > maxJointTitleRunes {
		title = strings.TrimSpace(string([]rune(title)[:maxJointTitleRunes]))
	}
	tail = truncateJointWords(tail, maxJointFactWords, maxJointEditorialRunes/2)
	tailWords, tailRunes := len(strings.Fields(tail)), utf8.RuneCountInString(tail)
	caption = truncateJointWords(caption, max(0, maxJointEditorialWords-tailWords), max(0, maxJointEditorialRunes-tailRunes-2))
	editorial := tail
	if caption != "" && tail != "" {
		editorial = strings.TrimRight(caption, ". ") + ". " + tail
	} else if caption != "" {
		editorial = caption
	}
	if editorial == "" {
		return "title: " + title + " | text: <|image|>"
	}
	return "title: " + title + " | text: " + editorial + " <|image|>"
}

// jointFacts renders the image facts compactly: "Persons: A, B. Keywords: x,
// y. Location: L. Date: YYYY-MM-DD", deduplicated case-insensitively, with a
// keyword that names a person shown kept once.
func jointFacts(facts map[string][]string) string {
	seen := map[string]bool{}
	var out []string
	for _, f := range jointFactLabels {
		var values []string
		for _, line := range facts[f.label] {
			items := []string{line}
			if jointListLimits[f.label] > 0 {
				items = strings.Split(line, ",")
			}
			for _, v := range items {
				v = strings.Join(strings.Fields(v), " ")
				if f.label == "Captured" {
					if d := reJointDatePrefix.FindString(v); d != "" {
						v = d
					}
				}
				key := strings.ToLower(v)
				if v == "" || seen[key] {
					continue
				}
				if limit := jointListLimits[f.label]; limit > 0 && len(values) == limit {
					break
				}
				if jointListLimits[f.label] > 0 {
					seen[key] = true
				}
				values = append(values, v)
			}
			if jointListLimits[f.label] == 0 && len(values) > 0 {
				break // one location, one date
			}
		}
		if len(values) > 0 {
			out = append(out, f.out+": "+strings.Join(values, ", "))
		}
	}
	return strings.Join(out, ". ")
}

// appendUniqueText appends a non-empty value not already present
// (case-insensitively).
func appendUniqueText(list []string, v string) []string {
	if v = strings.TrimSpace(v); v == "" {
		return list
	}
	for _, have := range list {
		if strings.EqualFold(have, v) {
			return list
		}
	}
	return append(list, v)
}

// imageKey caches an image vector by organization, media type, resize edge,
// verified content digest, region label, normalized crop bbox, and paired text
// digest so multi-crop and joint vectors never collide in cache.
func (i *ingester) imageKey(org string, spec imageSegmentSpec) [32]byte {
	regionLabel := ""
	cropBBoxKey := ""
	if r := spec.segment.Region; r != nil {
		regionLabel = r.Label
		cropBBoxKey = fmt.Sprintf("%g,%g,%g,%g", r.X, r.Y, r.Width, r.Height)
	}
	textSHA := ""
	if spec.text != "" {
		sum := sha256.Sum256([]byte(spec.text))
		textSHA = hex.EncodeToString(sum[:])
	}
	return sha256.Sum256([]byte(
		org + "\x00image:v3\x00" +
			spec.bp.MediaType + "\x00" +
			strconv.Itoa(i.config.ImageMaxEdge) + "\x00" +
			spec.bp.SHA256 + "\x00" +
			regionLabel + "\x00" +
			cropBBoxKey + "\x00" +
			textSHA,
	))
}

type subImager interface {
	SubImage(r image.Rectangle) image.Image
}

// jpegCropBuffer satisfies the JPEG encoder's byte writer interface, so it
// can append compressed bytes directly instead of copying through bufio.
type jpegCropBuffer []byte

func (b *jpegCropBuffer) Write(p []byte) (int, error) {
	*b = append(*b, p...)
	return len(p), nil
}

func (b *jpegCropBuffer) WriteByte(v byte) error {
	*b = append(*b, v)
	return nil
}

func (*jpegCropBuffer) Flush() error { return nil }

// cropImageBytes extracts a normalized sub-region from a decoded, upright
// JPEG/PNG/WebP image, caps its long edge, and re-encodes it (PNG stays PNG,
// anything else becomes JPEG). If the crop cannot be encoded within
// maxImageBytes, it falls back to raw bytes.
func cropImageBytes(decoded image.Image, format string, raw []byte, mediaType string, crop imageCropSpec, maxEdge int) ([]byte, string) {
	bounds := decoded.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	if w < 2 || h < 2 {
		return raw, mediaType
	}
	x0 := bounds.Min.X + int(math.Round(crop.x*float64(w)))
	y0 := bounds.Min.Y + int(math.Round(crop.y*float64(h)))
	cw := max(1, int(math.Round(crop.width*float64(w))))
	ch := max(1, int(math.Round(crop.height*float64(h))))
	x1 := min(bounds.Max.X, x0+cw)
	y1 := min(bounds.Max.Y, y0+ch)
	if x0 < bounds.Min.X {
		x0 = bounds.Min.X
	}
	if y0 < bounds.Min.Y {
		y0 = bounds.Min.Y
	}
	if x0 >= x1 || y0 >= y1 {
		return raw, mediaType
	}
	rect := image.Rect(x0, y0, x1, y1)
	isPNG := mediaType == "image/png" || format == "png"
	var cropped image.Image
	if edge := max(rect.Dx(), rect.Dy()); edge > maxEdge {
		width := max(1, int(math.RoundToEven(float64(rect.Dx()*maxEdge)/float64(edge))))
		height := max(1, int(math.RoundToEven(float64(rect.Dy()*maxEdge)/float64(edge))))
		if isPNG {
			// The provider converts PNG to straight RGB before resizing.
			// A premultiplied resize would change colors near transparency.
			if src, ok := decoded.(interface{ Opaque() bool }); !ok || !src.Opaque() {
				decoded = opaqueCropImage{decoded}
			}
		}
		cropped = resizeCrop(decoded, rect, width, height)
	} else if si, ok := decoded.(subImager); ok {
		cropped = si.SubImage(rect)
	} else {
		dst := image.NewRGBA(image.Rect(0, 0, rect.Dx(), rect.Dy()))
		draw.Draw(dst, dst.Bounds(), decoded, rect.Min, draw.Src)
		cropped = dst
	}
	if isPNG {
		var buf bytes.Buffer
		if err := png.Encode(&buf, cropped); err != nil || buf.Len() == 0 || int64(buf.Len()) > maxImageBytes {
			return raw, mediaType
		}
		return buf.Bytes(), "image/png"
	}
	// Estimate initial capacity from the original's compressed bytes per
	// pixel. Cap the estimate since detail can vary across crops.
	area := int64(cropped.Bounds().Dx()) * int64(cropped.Bounds().Dy())
	sourceArea := int64(w) * int64(h)
	capacity := min(256<<10, 1024+int(int64(len(raw))*area/sourceArea))
	buf := make(jpegCropBuffer, 0, capacity)
	if err := jpeg.Encode(&buf, cropped, &jpeg.Options{Quality: 90}); err != nil || len(buf) == 0 || int64(len(buf)) > maxImageBytes {
		return raw, mediaType
	}
	return buf, "image/jpeg"
}

type opaqueCropImage struct{ image.Image }

func (src opaqueCropImage) At(x, y int) color.Color {
	pixel := src.Image.At(x, y)
	if c, ok := pixel.(color.NRGBA64); ok {
		c.A = 0xffff
		return c
	}
	c := color.NRGBAModel.Convert(pixel).(color.NRGBA)
	c.A = 255
	return c
}

// Resize along one row or column at a time. The 8-bit intermediate avoids
// x/image's full-frame float64 scratch (32 bytes per pixel). Both passes
// use the provider's bicubic kernel.
func resizeCrop(src image.Image, rect image.Rectangle, width, height int) *image.RGBA {
	rows := image.NewRGBA(image.Rect(0, 0, width, rect.Dy()))
	horizontal := xdraw.CatmullRom.NewScaler(width, 1, rect.Dx(), 1)
	for y := range rect.Dy() {
		horizontal.Scale(rows, image.Rect(0, y, width, y+1), src,
			image.Rect(rect.Min.X, rect.Min.Y+y, rect.Max.X, rect.Min.Y+y+1), draw.Src, nil)
	}
	dst := image.NewRGBA(image.Rect(0, 0, width, height))
	vertical := xdraw.CatmullRom.NewScaler(1, height, 1, rect.Dy())
	for x := range width {
		vertical.Scale(dst, image.Rect(x, 0, x+1, height), rows,
			image.Rect(x, 0, x+1, rect.Dy()), draw.Src, nil)
	}
	return dst
}

// encodeImageCrops shares read-only decoded pixels across the requested crops.
func encodeImageCrops(decoded image.Image, format string, raw []byte, mediaType string, crops []imageCropSpec, maxEdge int) []imageInput {
	out := make([]imageInput, len(crops))
	var workers sync.WaitGroup
	encode := func(n int, crop imageCropSpec) {
		out[n].data, out[n].mediaType = cropImageBytes(decoded, format, raw, mediaType, crop, maxEdge)
	}
	for n, crop := range crops {
		if n == len(crops)-1 {
			encode(n, crop)
		} else {
			workers.Go(func() { encode(n, crop) })
		}
	}
	workers.Wait()
	return out
}

// embedImageSpecs returns one vector per image segment spec, reading each
// uncached Blob Part at most once. Pure image and joint image+text inputs are
// cut into separate requests of at most maxImagesPerRequest images and
// maxImageRequestBytes of image bytes, which the image batcher combines with
// other Versions of the Organization unless BatchWaitMS is 0.
func (i *ingester) embedImageSpecs(ctx context.Context, req *quivrplugin.IngestRequest, specs []imageSegmentSpec) ([][]float32, error) {
	vectors := make([][]float32, len(specs))
	keys := make([][32]byte, len(specs))
	var missing []int
	for n, spec := range specs {
		keys[n] = i.imageKey(req.OrganizationID, spec)
		if vectors[n] = i.get(keys[n]); vectors[n] == nil {
			missing = append(missing, n)
		}
	}
	// Only pair two cache misses for the same uncropped Blob Part. A cached
	// sibling keeps the missing segment on its normal single-vector route.
	var partners map[int]int
	var pairedJoints map[int]bool
	if i.config.PairedImageVisionReuse {
		partners = make(map[int]int)
		pairedJoints = make(map[int]bool)
		fullByPart := map[string]int{}
		for _, idx := range missing {
			spec := specs[idx]
			if spec.crop != nil {
				continue
			}
			if spec.text == "" {
				fullByPart[spec.bp.Key] = idx
			} else if full, ok := fullByPart[spec.bp.Key]; ok {
				partners[full] = idx
				pairedJoints[idx] = true
			}
		}
	}
	type decodedImage struct {
		img    image.Image
		format string
		err    error
	}
	type cropSource struct {
		digest    string
		mediaType string
	}
	type cropSet struct {
		regions []imageCropSpec
		inputs  []imageInput
	}
	crops := map[cropSource]*cropSet{}
	for _, idx := range missing {
		spec := specs[idx]
		if spec.crop == nil {
			continue
		}
		key := cropSource{spec.bp.SHA256, spec.bp.MediaType}
		set := crops[key]
		if set == nil {
			set = &cropSet{}
			crops[key] = set
		}
		if !slices.Contains(set.regions, *spec.crop) {
			set.regions = append(set.regions, *spec.crop)
		}
	}
	rawBlobs := map[string][]byte{}
	decodedBlobs := map[string]decodedImage{}
	warned := map[string]bool{}
	readRaw := func(bp quivrplugin.IngestBlobPart) ([]byte, error) {
		if data, ok := rawBlobs[bp.Key]; ok {
			return data, nil
		}
		data, err := bp.ReadBlob(ctx, maxImageBytes)
		if err != nil {
			return nil, err
		}
		rawBlobs[bp.Key] = data
		return data, nil
	}
	prepareInput := func(spec imageSegmentSpec) (imageInput, error) {
		raw, err := readRaw(spec.bp)
		if err != nil {
			return imageInput{}, err
		}
		data, mediaType := raw, spec.bp.MediaType
		if spec.crop != nil {
			// Read and verify each Part's reference before reusing a derivative.
			// The digest identifies the pixels and EXIF data.
			digest := spec.bp.SHA256
			dec, ok := decodedBlobs[digest]
			if !ok {
				dec.img, dec.format, dec.err = image.Decode(bytes.NewReader(raw))
				if dec.err == nil {
					// Crops are regions of the upright frame: an original
					// with an EXIF rotation is turned before it is cut.
					dec.img = orientImage(dec.img, exifOrientation(raw))
				}
				decodedBlobs[digest] = dec
			}
			if dec.err != nil {
				if i.provider.log != nil && !warned[spec.bp.Key] {
					i.provider.log.Warn("image crop fell back to the full frame: the image could not be decoded",
						"part_key", spec.bp.Key, "media_type", mediaType, "error", dec.err)
					warned[spec.bp.Key] = true
				}
			} else {
				set := crops[cropSource{digest, mediaType}]
				if set.inputs == nil {
					set.inputs = encodeImageCrops(dec.img, dec.format, raw, mediaType, set.regions, i.config.ImageMaxEdge)
				}
				derivative := set.inputs[slices.Index(set.regions, *spec.crop)]
				data, mediaType = derivative.data, derivative.mediaType
			}
		}
		return imageInput{mediaType: mediaType, data: data, text: spec.text}, nil
	}

	// One open request per kind. A request is sent as soon as it is full, so
	// the provider embeds while later Blob Parts are still being read.
	type imageCall struct {
		indexes []int
		inputs  []imageInput
		bytes   int64
		result  <-chan imageResult // batched; nil when sent directly
		vectors [][]float32        // sent directly
		err     error
	}
	var calls []*imageCall
	type imageKind struct {
		joint  bool
		paired bool
	}
	kinds := []imageKind{{}, {joint: true}, {joint: true, paired: true}}
	open := map[imageKind]*imageCall{}
	var readErr error
	stop := false
	send := func(kind imageKind) {
		call := open[kind]
		delete(open, kind)
		calls = append(calls, call)
		if i.config.BatchWaitMS > 0 {
			call.result, call.err = i.images.submit(ctx, req.OrganizationID, kind.joint, call.inputs, req.InvocationID)
		} else {
			// Batching disabled: this Version's requests, one at a time.
			call.vectors, call.err = i.provider.requestImages(ctx, call.inputs, "document", []string{req.InvocationID}, false)
		}
		stop = call.err != nil
	}
	for _, idx := range missing {
		if pairedJoints[idx] {
			continue
		}
		item, err := prepareInput(specs[idx])
		if err != nil {
			readErr, stop = err, true
			break
		}
		partner, paired := partners[idx]
		if paired {
			item.paired = true
			item.text = specs[partner].text
		}
		kind := imageKind{joint: item.text != "", paired: paired}
		if call := open[kind]; call != nil && call.bytes+int64(len(item.data)) > maxImageRequestBytes {
			if send(kind); stop {
				break
			}
		}
		call := open[kind]
		if call == nil {
			call = &imageCall{}
			open[kind] = call
		}
		call.indexes = append(call.indexes, idx)
		if paired {
			call.indexes = append(call.indexes, partner)
		}
		call.inputs = append(call.inputs, item)
		call.bytes += int64(len(item.data))
		if len(call.inputs) == maxImagesPerRequest {
			if send(kind); stop {
				break
			}
		}
	}
	for _, kind := range kinds {
		if open[kind] != nil && !stop {
			send(kind)
		}
	}

	// Keep every completed request for a retry, then report the first failure.
	var firstErr error
	for _, call := range calls {
		err := call.err
		if err == nil && call.result != nil {
			select {
			case out := <-call.result:
				call.vectors, err = out.vectors, out.err
			case <-ctx.Done():
				err = ctx.Err()
			}
		}
		if err == nil {
			for n, k := range call.indexes {
				vectors[k] = call.vectors[n]
				i.put(keys[k], call.vectors[n])
			}
		}
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if readErr != nil {
		return nil, readErr
	}
	if firstErr != nil {
		err := firstErr
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			err = quivrplugin.RetryableIngestError("provider_unavailable", "image embedding cancelled")
		}
		var e *quivrplugin.IngestError
		if errors.As(err, &e) && e.Retryable {
			return nil, incompleteEmbedding(e, "image embedding is incomplete; completed batches are kept for retry")
		}
		return nil, err
	}
	return vectors, nil
}

// embedImageQuery encodes an image query on the configured provider. The
// local query encoder is text-only, so image queries never use it.
func (i *ingester) embedImageQuery(ctx context.Context, req *quivrplugin.QueryRequest) ([]float32, error) {
	blob := req.Query.Blob
	if !i.config.EnableImages || blob == nil || !imageMediaTypes[blob.MediaType] {
		return nil, quivrplugin.TerminalIngestError("invalid_query", "query must be a JPEG, PNG or WebP image")
	}
	data, err := blob.ReadBlob(ctx, maxImageBytes)
	if err != nil {
		return nil, err
	}
	vectors, err := i.provider.requestImages(ctx, []imageInput{{mediaType: blob.MediaType, data: data}}, "query", []string{req.InvocationID}, false)
	if err != nil {
		return nil, err
	}
	return vectors[0], nil
}
