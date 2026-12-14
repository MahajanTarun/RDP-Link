package host

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/maphash"
	"image"
	"image/draw"
	"image/jpeg"
	"net/http"
	"strconv"
	"time"
)

// GET /frame.delta sends only what changed since the picture a viewer already
// has, instead of the whole screen. Typing one letter costs a few kilobytes
// instead of a few hundred, and scrolled text is moved on the viewer's side.
//
// Request:  /frame.delta?since=<tag>&wait=1   (tag is empty for the first one)
// Answer:   204 when nothing changed, otherwise this body, big endian:
//
//	"RLD1"  magic
//	u64     tag of the picture this body leads to; send it as the next since
//	u16 u16 width and height of the screen
//	u16     number of moves
//	u16     number of tiles
//	moves:  u16 sx, sy, w, h, dx, dy   copy inside the old picture
//	tiles:  u16 x, y, w, h, u32 size, size bytes of JPEG
//
// Moves are applied in order before the tiles. A body that does not build on
// the viewer's picture carries a single tile that covers the whole screen.
// Each tile is always encoded from the captured pixels, so errors never add up.

const (
	deltaMagic  = "RLD1"
	deltaTile   = 64 // a multiple of the 16 px JPEG block, so edges stay clean
	jpegQuality = 72
	// maxSentFrames bounds the pictures kept to compare against: one for each
	// viewer that is connected at the same time.
	maxSentFrames = 4
	maxDeltaSide  = 1<<16 - 1
)

type deltaMove struct {
	src image.Rectangle
	dst image.Point
}

type sentFrame struct {
	tag uint64
	img *image.RGBA
}

// frameSeed makes picture tags unguessable and different in every process, so
// a viewer that reconnects to a restarted host starts with a full picture.
var frameSeed = maphash.MakeSeed()

func pictureHash(img *image.RGBA) uint64 {
	var h maphash.Hash
	h.SetSeed(frameSeed)
	var size [8]byte
	binary.BigEndian.PutUint32(size[:4], uint32(img.Rect.Dx())) // #nosec G115 -- a screen size
	binary.BigEndian.PutUint32(size[4:], uint32(img.Rect.Dy())) // #nosec G115 -- a screen size
	_, _ = h.Write(size[:])
	_, _ = h.Write(img.Pix)
	if sum := h.Sum64(); sum != 0 {
		return sum
	}
	return 1 // zero means "no picture yet"
}

// setFrame publishes a captured picture. It reports false when the pixels are
// the ones already published. The picture must not be modified afterwards.
func (a *Agent) setFrame(img *image.RGBA, at time.Time) bool {
	hash := pictureHash(img)
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.raw != nil && hash == a.frameHash {
		return false
	}
	a.raw = img
	a.frameJPG = nil // encoded when somebody asks for the whole picture
	a.frameSeq++
	a.frameHash = hash
	a.frameAt = at
	a.announceFrameLocked()
	return true
}

func encodeJPEG(img image.Image) ([]byte, error) {
	var buf bytes.Buffer
	err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: jpegQuality})
	return buf.Bytes(), err
}

// rememberSent keeps a picture a viewer now has, replacing the oldest one.
func (a *Agent) rememberSent(tag uint64, img *image.RGBA) {
	a.sentMu.Lock()
	defer a.sentMu.Unlock()
	for i, f := range a.sent {
		if f.tag == tag {
			a.sent = append(append(a.sent[:i:i], a.sent[i+1:]...), f)
			return
		}
	}
	a.sent = append(a.sent, sentFrame{tag, img})
	if len(a.sent) > maxSentFrames {
		a.sent = append([]sentFrame(nil), a.sent[1:]...)
	}
}

func (a *Agent) sentPicture(tag uint64) *image.RGBA {
	a.sentMu.Lock()
	defer a.sentMu.Unlock()
	for _, f := range a.sent {
		if f.tag == tag {
			return f.img
		}
	}
	return nil
}

// forgetSent frees the kept pictures once nobody is watching.
func (a *Agent) forgetSent() {
	a.sentMu.Lock()
	a.sent = nil
	a.sentMu.Unlock()
}

func rowOf(img *image.RGBA, x0, x1, y int) []byte {
	start := (y-img.Rect.Min.Y)*img.Stride + (x0-img.Rect.Min.X)*4
	return img.Pix[start : start+(x1-x0)*4]
}

// dirtyTiles marks the grid cells in which two pictures of one size differ.
func dirtyTiles(old, cur *image.RGBA) (grid []bool, cols, rows int) {
	b := cur.Rect
	cols, rows = (b.Dx()+deltaTile-1)/deltaTile, (b.Dy()+deltaTile-1)/deltaTile
	grid = make([]bool, cols*rows)
	for y := b.Min.Y; y < b.Max.Y; y++ {
		if bytes.Equal(rowOf(old, b.Min.X, b.Max.X, y), rowOf(cur, b.Min.X, b.Max.X, y)) {
			continue
		}
		line := grid[(y-b.Min.Y)/deltaTile*cols:]
		for c := 0; c < cols; c++ {
			if line[c] {
				continue
			}
			x0 := b.Min.X + c*deltaTile
			x1 := min(x0+deltaTile, b.Max.X)
			line[c] = !bytes.Equal(rowOf(old, x0, x1, y), rowOf(cur, x0, x1, y))
		}
	}
	return grid, cols, rows
}

// tileRects joins marked cells into rectangles: first along a row, then down.
func tileRects(grid []bool, cols, rows int, bounds image.Rectangle) []image.Rectangle {
	var out []image.Rectangle
	for r := 0; r < rows; r++ {
		for c := 0; c < cols; c++ {
			if !grid[r*cols+c] {
				continue
			}
			end := c
			for end < cols && grid[r*cols+end] {
				end++
			}
			last := r + 1
			for last < rows && allSet(grid[last*cols+c:last*cols+end]) {
				last++
			}
			for y := r; y < last; y++ {
				for x := c; x < end; x++ {
					grid[y*cols+x] = false
				}
			}
			rect := image.Rect(c*deltaTile, r*deltaTile, end*deltaTile, last*deltaTile)
			out = append(out, rect.Add(bounds.Min).Intersect(bounds))
			c = end - 1
		}
	}
	return out
}

func allSet(cells []bool) bool {
	for _, v := range cells {
		if !v {
			return false
		}
	}
	return true
}

// findScroll looks for one vertical shift that explains the change in area. It
// compares the middle half of the rows, so a scroll bar does not hide it.
func findScroll(old, cur *image.RGBA, area image.Rectangle) int {
	if area.Dy() < 2*deltaTile || area.Dx() < deltaTile {
		return 0
	}
	x0, x1 := area.Min.X+area.Dx()/4, area.Max.X-area.Dx()/4
	const seen = -1
	where := make(map[uint64]int, area.Dy())
	for y := area.Min.Y; y < area.Max.Y; y++ {
		h := maphash.Bytes(frameSeed, rowOf(old, x0, x1, y))
		if _, twice := where[h]; twice {
			where[h] = seen // blank lines and the like say nothing
		} else {
			where[h] = y
		}
	}
	votes := map[int]int{}
	best, unique := 0, 0
	for y := area.Min.Y; y < area.Max.Y; y++ {
		from, ok := where[maphash.Bytes(frameSeed, rowOf(cur, x0, x1, y))]
		if !ok || from == seen {
			continue
		}
		unique++
		shift := from - y
		votes[shift]++
		if votes[shift] > votes[best] {
			best = shift
		}
	}
	if best == 0 || votes[best] < 16 || votes[best]*2 < unique {
		return 0
	}
	return best
}

// scrollMoves finds scrolled content and returns the copies that reproduce it
// together with the picture a viewer has after making them.
func scrollMoves(old, cur *image.RGBA, area image.Rectangle) ([]deltaMove, *image.RGBA) {
	shift := findScroll(old, cur, area)
	if shift == 0 {
		return nil, old
	}
	// Rows that can be filled from inside the area.
	y0, y1 := max(area.Min.Y, area.Min.Y-shift), min(area.Max.Y, area.Max.Y-shift)
	if y1-y0 < deltaTile/2 {
		return nil, old
	}
	var moves []deltaMove
	for x := area.Min.X; x < area.Max.X; x += deltaTile {
		x1 := min(x+deltaTile, area.Max.X)
		gain := 0
		for y := y0; y < y1; y++ {
			want := rowOf(cur, x, x1, y)
			if bytes.Equal(rowOf(old, x, x1, y+shift), want) {
				gain++
			}
			if bytes.Equal(rowOf(old, x, x1, y), want) {
				gain--
			}
		}
		if gain <= 0 {
			continue // this column did not scroll
		}
		if n := len(moves); n > 0 && moves[n-1].src.Max.X == x {
			moves[n-1].src.Max.X = x1
			continue
		}
		moves = append(moves, deltaMove{
			src: image.Rect(x, y0+shift, x1, y1+shift),
			dst: image.Pt(x, y0),
		})
	}
	if len(moves) == 0 {
		return nil, old
	}
	after := image.NewRGBA(old.Rect)
	copy(after.Pix, old.Pix)
	for _, m := range moves {
		draw.Draw(after, m.src.Sub(m.src.Min).Add(m.dst), old, m.src.Min, draw.Src)
	}
	return moves, after
}

func area(rects []image.Rectangle) int {
	sum := 0
	for _, r := range rects {
		sum += r.Dx() * r.Dy()
	}
	return sum
}

func union(rects []image.Rectangle) image.Rectangle {
	var all image.Rectangle
	for _, r := range rects {
		all = all.Union(r)
	}
	return all
}

// pictureDelta returns the moves and tiles that turn old into cur. ok is false
// when sending the whole picture is the better choice.
func pictureDelta(old, cur *image.RGBA) (moves []deltaMove, tiles []image.Rectangle, ok bool) {
	if old == nil || old.Rect != cur.Rect || old.Stride != cur.Stride {
		return nil, nil, false
	}
	grid, cols, rows := dirtyTiles(old, cur)
	tiles = tileRects(grid, cols, rows, cur.Rect)
	whole := cur.Rect.Dx() * cur.Rect.Dy()
	// A scroll is worth looking for only when a good part has changed.
	if area(tiles)*12 > whole {
		if found, after := scrollMoves(old, cur, union(tiles)); len(found) > 0 {
			grid, cols, rows = dirtyTiles(after, cur)
			if left := tileRects(grid, cols, rows, cur.Rect); area(left) < area(tiles) {
				moves, tiles = found, left
			}
		}
	}
	return moves, tiles, area(tiles)*10 < whole*9
}

type encodedTile struct {
	rect image.Rectangle
	data []byte
}

func packDelta(tag uint64, bounds image.Rectangle, moves []deltaMove, tiles []encodedTile) []byte {
	size := 20 + 12*len(moves)
	for _, t := range tiles {
		size += 12 + len(t.data)
	}
	out := make([]byte, 0, size)
	u16 := func(values ...int) {
		for _, v := range values {
			out = binary.BigEndian.AppendUint16(out, uint16(v)) // #nosec G115 -- sides are checked against maxDeltaSide
		}
	}
	out = append(out, deltaMagic...)
	out = binary.BigEndian.AppendUint64(out, tag)
	u16(bounds.Dx(), bounds.Dy(), len(moves), len(tiles))
	at := bounds.Min
	for _, m := range moves {
		u16(m.src.Min.X-at.X, m.src.Min.Y-at.Y, m.src.Dx(), m.src.Dy(), m.dst.X-at.X, m.dst.Y-at.Y)
	}
	for _, t := range tiles {
		u16(t.rect.Min.X-at.X, t.rect.Min.Y-at.Y, t.rect.Dx(), t.rect.Dy())
		out = binary.BigEndian.AppendUint32(out, uint32(len(t.data))) // #nosec G115 -- one encoded screen
		out = append(out, t.data...)
	}
	return out
}

var errNoFrame = errors.New("no frame")

// frameDelta builds the body for a viewer that has the picture since. It
// returns nil when that is the current picture.
func (a *Agent) frameDelta(since uint64) ([]byte, error) {
	a.mu.Lock()
	cur, tag := a.raw, a.frameHash
	a.mu.Unlock()
	if cur == nil || cur.Rect.Dx() > maxDeltaSide || cur.Rect.Dy() > maxDeltaSide {
		return nil, errNoFrame
	}
	if since == tag {
		return nil, nil
	}
	var old *image.RGBA
	if since != 0 {
		old = a.sentPicture(since)
	}
	moves, rects, ok := pictureDelta(old, cur)
	var tiles []encodedTile
	if ok {
		for _, r := range rects {
			data, err := encodeJPEG(cur.SubImage(r))
			if err != nil {
				return nil, err
			}
			tiles = append(tiles, encodedTile{r, data})
		}
	} else {
		moves = nil
		data, err := a.jpegOf(cur, tag)
		if err != nil {
			return nil, err
		}
		tiles = []encodedTile{{cur.Rect, data}}
	}
	a.rememberSent(tag, cur)
	return packDelta(tag, cur.Rect, moves, tiles), nil
}

// jpegOf encodes a whole picture once and shares it between viewers.
func (a *Agent) jpegOf(img *image.RGBA, tag uint64) ([]byte, error) {
	a.encodeMu.Lock()
	defer a.encodeMu.Unlock()
	a.mu.Lock()
	if a.frameHash == tag && len(a.frameJPG) > 0 {
		defer a.mu.Unlock()
		return a.frameJPG, nil
	}
	a.mu.Unlock()
	data, err := encodeJPEG(img)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	if a.frameHash == tag {
		a.frameJPG = data
	}
	a.mu.Unlock()
	return data, nil
}

func (a *Agent) handleFrameDelta(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method", http.StatusMethodNotAllowed)
		return
	}
	if !a.auth(w, r) {
		return
	}
	// A tag that cannot be read is one this host did not send: start afresh.
	since, _ := strconv.ParseUint(r.URL.Query().Get("since"), 16, 64)
	have := ""
	if since != 0 {
		have = frameTag(since)
	}
	a.awaitFrameAfter(r, have)
	body, err := a.frameDelta(since)
	w.Header().Set("Cache-Control", "no-store")
	if err != nil {
		http.Error(w, "no frame", http.StatusServiceUnavailable)
		return
	}
	if body == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.Header().Set("X-Frame-Age", a.frameAge())
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	_, _ = w.Write(body)
}
