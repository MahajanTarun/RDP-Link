package host

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

// deltaClient rebuilds the screen the way a viewer does.
type deltaClient struct {
	img   *image.RGBA
	tag   uint64
	tiles int
	moves int
}

func (c *deltaClient) apply(t *testing.T, body []byte) {
	t.Helper()
	if string(body[:4]) != deltaMagic {
		t.Fatalf("bad magic %q", body[:4])
	}
	u16 := func(at int) int { return int(binary.BigEndian.Uint16(body[at:])) }
	c.tag = binary.BigEndian.Uint64(body[4:])
	bounds := image.Rect(0, 0, u16(12), u16(14))
	c.moves, c.tiles = u16(16), u16(18)
	if c.img == nil || c.img.Rect != bounds {
		c.img = image.NewRGBA(bounds)
	}
	at := 20
	for i := 0; i < c.moves; i++ {
		src := image.Rect(0, 0, u16(at+4), u16(at+6)).Add(image.Pt(u16(at), u16(at+2)))
		dst := image.Rect(0, 0, u16(at+4), u16(at+6)).Add(image.Pt(u16(at+8), u16(at+10)))
		draw.Draw(c.img, dst, c.img, src.Min, draw.Src)
		at += 12
	}
	for i := 0; i < c.tiles; i++ {
		r := image.Rect(0, 0, u16(at+4), u16(at+6)).Add(image.Pt(u16(at), u16(at+2)))
		n := int(binary.BigEndian.Uint32(body[at+8:]))
		at += 12
		tile, err := jpeg.Decode(bytes.NewReader(body[at : at+n]))
		if err != nil || tile.Bounds().Dx() != r.Dx() || tile.Bounds().Dy() != r.Dy() {
			t.Fatalf("tile %v: %v", r, err)
		}
		draw.Draw(c.img, r, tile, tile.Bounds().Min, draw.Src)
		at += n
	}
	if at != len(body) {
		t.Fatalf("%d bytes left over", len(body)-at)
	}
}

// off is the mean difference per channel between two pictures.
func off(a, b *image.RGBA) float64 {
	sum := 0
	for i := range a.Pix {
		d := int(a.Pix[i]) - int(b.Pix[i])
		sum += max(d, -d)
	}
	return float64(sum) / float64(len(a.Pix))
}

// page draws lines of grey "text", each line different, starting at line first.
func page(w, h, first int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(img, img.Rect, image.White, image.Point{}, draw.Src)
	for line := 0; line*16 < h; line++ {
		rng := rand.New(rand.NewSource(int64(first + line)))
		for x := 8; x+8 < w; x += 8 {
			if rng.Intn(4) > 0 {
				glyph := image.Rect(x, line*16+3, x+3+rng.Intn(4), line*16+7+rng.Intn(6))
				draw.Draw(img, glyph, image.NewUniform(color.Gray{uint8(rng.Intn(90))}), image.Point{}, draw.Src)
			}
		}
	}
	return img
}

func clone(img *image.RGBA) *image.RGBA {
	out := image.NewRGBA(img.Rect)
	copy(out.Pix, img.Pix)
	return out
}

func step(t *testing.T, a *Agent, c *deltaClient, next *image.RGBA) int {
	t.Helper()
	a.setFrame(next, time.Now())
	body, err := a.frameDelta(c.tag)
	if err != nil || body == nil {
		t.Fatalf("no delta: %v", err)
	}
	c.apply(t, body)
	if d := off(c.img, next); d > 4 {
		t.Fatalf("the viewer's picture is off by %.1f", d)
	}
	return len(body)
}

func TestTypingSendsOneSmallTile(t *testing.T) {
	a, c := New("1", "h", "secret", 0), &deltaClient{}
	screen := page(1920, 1080, 0)
	full := step(t, a, c, screen)
	if c.tiles != 1 || c.moves != 0 {
		t.Fatalf("first picture: %d tiles, %d moves", c.tiles, c.moves)
	}
	typed := clone(screen)
	draw.Draw(typed, image.Rect(500, 500, 508, 512), image.Black, image.Point{}, draw.Src)
	small := step(t, a, c, typed)
	if c.tiles != 1 || small*20 > full {
		t.Fatalf("one letter cost %d of %d bytes in %d tiles", small, full, c.tiles)
	}
	if body, _ := a.frameDelta(c.tag); body != nil {
		t.Fatal("an unchanged screen was sent again")
	}
}

func TestScrollingMovesTheTextInsteadOfSendingIt(t *testing.T) {
	for _, shift := range []int{3, -5} {
		a, c := New("1", "h", "secret", 0), &deltaClient{}
		full := step(t, a, c, page(1280, 800, 100))
		size := step(t, a, c, page(1280, 800, 100+shift))
		if c.moves == 0 || size*3 > full {
			t.Fatalf("scroll by %d cost %d of %d bytes, %d moves", shift, size, full, c.moves)
		}
	}
}

func TestScrollLeavesTheSidebarAlone(t *testing.T) {
	a, c := New("1", "h", "secret", 0), &deltaClient{}
	build := func(first int) *image.RGBA {
		img := page(1280, 800, first)
		draw.Draw(img, image.Rect(0, 0, 256, 800), page(256, 800, 9000), image.Point{}, draw.Src)
		return img
	}
	step(t, a, c, build(0))
	before := clone(c.img)
	step(t, a, c, build(4))
	if c.moves == 0 {
		t.Fatal("no scroll found next to a sidebar")
	}
	side := image.Rect(0, 0, 256, 800)
	for y := side.Min.Y; y < side.Max.Y; y++ {
		if !bytes.Equal(rowOf(before, 0, 256, y), rowOf(c.img, 0, 256, y)) {
			t.Fatal("the sidebar was touched")
		}
	}
}

func TestRandomChangesNeverDrift(t *testing.T) {
	a, c := New("1", "h", "secret", 0), &deltaClient{}
	rng := rand.New(rand.NewSource(7))
	screen := page(701, 463, 0) // sides that are no multiple of a tile
	step(t, a, c, screen)
	for i := 0; i < 60; i++ {
		next := clone(screen)
		switch rng.Intn(3) {
		case 0:
			next = page(701, 463, rng.Intn(40))
		default:
			x, y := rng.Intn(690), rng.Intn(450)
			draw.Draw(next, image.Rect(x, y, x+rng.Intn(300)+1, y+rng.Intn(200)+1).Intersect(next.Rect),
				image.NewUniform(color.RGBA{uint8(rng.Intn(256)), uint8(rng.Intn(256)), 90, 255}), image.Point{}, draw.Src)
		}
		if !a.setFrame(next, time.Now()) {
			continue
		}
		screen = next
		if rng.Intn(3) == 0 {
			continue // a slow viewer misses pictures
		}
		body, err := a.frameDelta(c.tag)
		if err != nil || body == nil {
			t.Fatal(err)
		}
		c.apply(t, body)
		if d := off(c.img, screen); d > 5 {
			t.Fatalf("step %d: off by %.1f", i, d)
		}
	}
}

func TestUnknownTagOrNewSizeSendsTheWholeScreen(t *testing.T) {
	a, c := New("1", "h", "secret", 0), &deltaClient{}
	step(t, a, c, page(640, 480, 0))
	c.tag = 12345
	step(t, a, c, page(640, 480, 1))
	if c.tiles != 1 || c.moves != 0 {
		t.Fatal("an unknown tag must give one whole picture")
	}
	step(t, a, c, page(800, 600, 1))
	if c.img.Rect.Dx() != 800 {
		t.Fatal("the new size was not sent")
	}
	for i := 0; i < 20; i++ {
		step(t, a, c, page(640, 480, i))
	}
	if len(a.sent) > maxSentFrames {
		t.Fatalf("%d pictures kept", len(a.sent))
	}
}

func TestDeltaEndpoint(t *testing.T) {
	a := New("1", "h", "secret", 0)
	ask := func(query, password string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "/frame.delta"+query, nil)
		r.Header.Set("X-Office-Password", password)
		w := httptest.NewRecorder()
		a.handleFrameDelta(w, r)
		return w
	}
	if w := ask("", "secret"); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("no picture yet: %d", w.Code)
	}
	a.setFrame(page(320, 240, 0), time.Now())
	if w := ask("", "wrong"); w.Code != http.StatusUnauthorized {
		t.Fatalf("wrong password: %d", w.Code)
	}
	w := ask("?since=nonsense", "secret")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d", w.Code)
	}
	c := &deltaClient{}
	c.apply(t, w.Body.Bytes())
	if w := ask("?since="+strconv.FormatUint(c.tag, 16), "secret"); w.Code != http.StatusNoContent {
		t.Fatalf("unchanged: %d", w.Code)
	}
}

func BenchmarkDeltaTyping(b *testing.B) {
	old := page(1920, 1080, 0)
	cur := clone(old)
	draw.Draw(cur, image.Rect(500, 500, 508, 512), image.Black, image.Point{}, draw.Src)
	for i := 0; i < b.N; i++ {
		pictureDelta(old, cur)
	}
}

func BenchmarkDeltaScroll(b *testing.B) {
	old, cur := page(1920, 1080, 0), page(1920, 1080, 3)
	for i := 0; i < b.N; i++ {
		pictureDelta(old, cur)
	}
}
