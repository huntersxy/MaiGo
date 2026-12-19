package media

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/gif"
	"image/jpeg"
	"sync"

	xdraw "golang.org/x/image/draw"
	"golang.org/x/image/font"
	"golang.org/x/image/font/basicfont"
	"golang.org/x/image/math/fixed"
)

const (
	gifVisionMaxBytes       = 8 << 20
	gifVisionMaxCanvas      = 1024 * 1024
	gifVisionMaxFramePixels = 6 * 1024 * 1024
	gifVisionMaxFrames      = 240
	gifVisionLabelHeight    = 16
)

var gifVisionDecodeMu sync.Mutex

func IsGIF(data []byte) bool {
	return len(data) >= 6 && (string(data[:6]) == "GIF87a" || string(data[:6]) == "GIF89a")
}

// GIFForVision returns a single JPEG, keeping one GIF within one visual image slot.
// A static GIF is converted normally; a valid GIF over the animation budget uses only its first frame.
func GIFForVision(data []byte, maxSide int) (jpegData []byte, samples int, firstOnly bool, err error) {
	if !IsGIF(data) {
		return nil, 0, false, fmt.Errorf("invalid GIF signature")
	}
	if maxSide <= 0 || maxSide > 1024 {
		maxSide = 1024
	}
	bounded := data[:min(len(data), gifVisionMaxBytes)]
	cfg, err := gif.DecodeConfig(bytes.NewReader(bounded))
	if err != nil {
		return nil, 0, false, err
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > gifVisionMaxCanvas {
		return nil, 0, false, fmt.Errorf("GIF canvas exceeds the vision decode budget")
	}
	// Serialize frame decoding/composition so simultaneous animations cannot multiply the working set.
	gifVisionDecodeMu.Lock()
	defer gifVisionDecodeMu.Unlock()

	frameCount, budgetOK := gifVisionFrameCount(data, cfg.Width, cfg.Height)
	if !budgetOK || frameCount == 1 || maxSide < 48 {
		first, err := gif.Decode(bytes.NewReader(bounded))
		if err != nil {
			return nil, 0, false, err
		}
		w, h := gifVisionFit(cfg.Width, cfg.Height, maxSide)
		canvas := image.NewRGBA(image.Rect(0, 0, cfg.Width, cfg.Height))
		draw.Draw(canvas, canvas.Bounds(), image.White, image.Point{}, draw.Src)
		draw.Draw(canvas, first.Bounds(), first, first.Bounds().Min, draw.Over)
		out := image.NewRGBA(image.Rect(0, 0, w, h))
		xdraw.ApproxBiLinear.Scale(out, out.Bounds(), canvas, canvas.Bounds(), draw.Src, nil)
		encoded, err := gifVisionJPEG(out)
		return encoded, 1, !budgetOK || frameCount > 1, err
	}
	anim, err := gif.DecodeAll(bytes.NewReader(data))
	if err != nil {
		return nil, 0, false, err
	}
	out, count := gifVisionStoryboard(anim, maxSide)
	encoded, err := gifVisionJPEG(out)
	return encoded, count, false, err
}

// Inspect image descriptors before DecodeAll can allocate one paletted buffer per frame.
func gifVisionFrameCount(data []byte, width, height int) (int, bool) {
	if len(data) < 13 || len(data) > gifVisionMaxBytes {
		return 0, false
	}
	colorTable := func(flag byte) int {
		if flag&0x80 == 0 {
			return 0
		}
		return 3 * (2 << (flag & 7))
	}
	subBlocks := func(i int) (int, bool) {
		for i < len(data) {
			n := int(data[i])
			i++
			if n == 0 {
				return i, true
			}
			i += n
		}
		return 0, false
	}
	read16 := func(i int) int { return int(binary.LittleEndian.Uint16(data[i : i+2])) }
	count, pixels := 0, int64(0)
	for i := 13 + colorTable(data[10]); i < len(data); {
		switch data[i] {
		case 0x3b:
			return count, count > 0
		case 0x21:
			var ok bool
			i, ok = subBlocks(i + 2)
			if !ok {
				return 0, false
			}
		case 0x2c:
			if len(data)-i < 10 {
				return 0, false
			}
			x, y, w, h := read16(i+1), read16(i+3), read16(i+5), read16(i+7)
			if w == 0 || h == 0 || x+w > width || y+h > height {
				return 0, false
			}
			count++
			pixels += int64(w) * int64(h)
			if count > gifVisionMaxFrames || pixels > gifVisionMaxFramePixels {
				return count, false
			}
			var ok bool
			i, ok = subBlocks(i + 11 + colorTable(data[i+9]))
			if !ok {
				return 0, false
			}
		default:
			return 0, false
		}
	}
	return 0, false
}

func gifVisionStoryboard(g *gif.GIF, maxSide int) (*image.RGBA, int) {
	n := len(g.Image)
	total := 0
	for _, delay := range g.Delay {
		total += max(delay, 1)
	}
	indexes := []int{0}
	if n > 2 {
		index, end := 0, max(g.Delay[0], 1)
		for _, target := range []int{total / 3, total * 2 / 3} {
			for index < n-1 && target >= end {
				index++
				end += max(g.Delay[index], 1)
			}
			if index > indexes[len(indexes)-1] && index < n-1 {
				indexes = append(indexes, index)
			}
		}
		// Long holds can hide all intermediate frames in the uniform time samples.
		if len(indexes) == 1 {
			indexes = append(indexes, n/2)
		}
	}
	indexes = append(indexes, n-1)
	cols, rows := 2, (len(indexes)+1)/2
	w, h := gifVisionFit(g.Config.Width, g.Config.Height, maxSide/2-gifVisionLabelHeight)
	tileWidth := max(w, 10)
	out := image.NewRGBA(image.Rect(0, 0, cols*tileWidth, rows*(h+gifVisionLabelHeight)))
	draw.Draw(out, out.Bounds(), image.White, image.Point{}, draw.Src)
	screen := image.NewRGBA(image.Rect(0, 0, g.Config.Width, g.Config.Height))
	var previous *image.RGBA
	var background image.Image = image.White
	if colors, ok := g.Config.ColorModel.(color.Palette); ok && int(g.BackgroundIndex) < len(colors) {
		background = image.NewUniform(colors[g.BackgroundIndex])
	}

	fillBackground := func(frame *image.Paletted) image.Image {
		if idx := int(g.BackgroundIndex); idx < len(frame.Palette) {
			if _, _, _, alpha := frame.Palette[idx].RGBA(); alpha == 0 {
				return image.White
			}
		}
		return background
	}
	draw.Draw(screen, screen.Bounds(), fillBackground(g.Image[0]), image.Point{}, draw.Src)

	sample := 0
	for i, frame := range g.Image {
		switch g.Disposal[i] {
		case gif.DisposalPrevious:
			if previous == nil {
				previous = image.NewRGBA(screen.Bounds())
			}
			draw.Draw(previous, frame.Bounds(), screen, frame.Bounds().Min, draw.Src)
		}
		draw.Draw(screen, frame.Bounds(), frame, frame.Bounds().Min, draw.Over)
		if i == indexes[sample] {
			x, y := sample%cols*tileWidth, sample/cols*(h+gifVisionLabelHeight)
			target := image.Rect(x, y+gifVisionLabelHeight, x+w, y+gifVisionLabelHeight+h)
			xdraw.ApproxBiLinear.Scale(out, target, screen, screen.Bounds(), draw.Src, nil)
			label := font.Drawer{Dst: out, Src: image.Black, Face: basicfont.Face7x13, Dot: fixed.P(x+1, y+12)}
			label.DrawString(fmt.Sprint(sample + 1))
			sample++
			if sample == len(indexes) {
				break
			}
		}
		switch g.Disposal[i] {
		case gif.DisposalBackground:
			draw.Draw(screen, frame.Bounds(), fillBackground(frame), image.Point{}, draw.Src)
		case gif.DisposalPrevious:
			draw.Draw(screen, frame.Bounds(), previous, frame.Bounds().Min, draw.Src)
		}
	}
	return out, len(indexes)
}

func gifVisionFit(w, h, side int) (int, int) {
	if big := max(w, h); big > side {
		return max(1, w*side/big), max(1, h*side/big)
	}
	return w, h
}

func gifVisionJPEG(img image.Image) ([]byte, error) {
	var buf bytes.Buffer
	err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85})
	return buf.Bytes(), err
}
