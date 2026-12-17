package main

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"strconv"
	"strings"
	"testing"
)

// tga32 builds an uncompressed 32bpp BGBA TGA (type 2, top-left origin) — the
// simplest real image encoding to construct by hand: no compression, no
// checksums, just an 18-byte header over BGRA pixels.
func tga32(w, h int, bgra []byte) []byte {
	if len(bgra) != w*h*4 {
		panic("tga32: wrong pixel count")
	}
	b := make([]byte, 0, 18+len(bgra))
	b = append(b,
		0, 0, 2, // id length, no colormap, uncompressed true-color
		0, 0, 0, 0, 0, // colormap spec
		0, 0, 0, 0, // x/y origin
		byte(w), byte(w >> 8), byte(h), byte(h >> 8),
		32,   // bits per pixel
		0x20, // top-left origin, 8 alpha bits
	)
	return append(b, bgra...)
}

// solidTGA is a w x h image whose every pixel is the same BGBA quad.
func solidTGA(w, h int, b, g, r, a byte) []byte {
	px := make([]byte, w*h*4)
	for i := 0; i < w*h; i++ {
		px[i*4+0] = b
		px[i*4+1] = g
		px[i*4+2] = r
		px[i*4+3] = a
	}
	return tga32(w, h, px)
}

func imageSrc(t *testing.T, body string, fixtures ...[]byte) string {
	t.Helper()
	var sb strings.Builder
	sb.WriteString("func main(){\n")
	for i, f := range fixtures {
		fmt.Fprintf(&sb, "f%d:=from_hex(\"%s\")\n", i, hex.EncodeToString(f))
	}
	sb.WriteString(body)
	sb.WriteString("\n}\n")
	return sb.String()
}

// TestImageDecodeTGA checks decode geometry, channel count and raw pixels.
// stb hands TGA back as RGBA (it swaps the file's BGRA order).
func TestImageDecodeTGA(t *testing.T) {
	// 2x2: red, green / blue, yellow (BGRA on disk)
	raw := tga32(2, 2, []byte{
		0, 0, 255, 255, // (0,0) red
		0, 255, 0, 255, // (1,0) green
		255, 0, 0, 255, // (0,1) blue
		255, 255, 0, 255, // (1,1) yellow
	})
	src := imageSrc(t, `
img:=image_decode(f0)
println(image_width(img),image_height(img),image_channels(img))
px:=image_pixels(img)
println(len(px),byte_at(px,0),byte_at(px,1),byte_at(px,2),byte_at(px,3))
println(byte_at(px,12),byte_at(px,13),byte_at(px,14),byte_at(px,15))
image_free(img)`, raw)
	want := "2 2 4\n16 255 0 0 255\n0 255 255 255\n"
	if got := runNative(t, src); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// TestImageResizeEncodeDiff exercises the whole pipeline: decode -> resize ->
// encode -> decode -> lossless diff, plus the change-gate metric.
func TestImageResizeEncodeDiff(t *testing.T) {
	// 4x4 gradient so the JPEG round-trip is measurably lossy.
	px := make([]byte, 4*4*4)
	for i := 0; i < 16; i++ {
		px[i*4+0] = byte(i * 16)     // B
		px[i*4+1] = byte(255 - i*8)  // G
		px[i*4+2] = byte(i * 32 % 256) // R
		px[i*4+3] = 255              // A
	}
	raw := tga32(4, 4, px)
	src := imageSrc(t, `
img:=image_decode(f0)
small:=image_resize(img,2,2)
println(image_width(small),image_height(small),image_channels(small))
println(len(image_pixels(small)))
png:=image_encode(small,"png",0)
back:=image_decode(png)
println(image_diff(small,back))
tga:=image_encode(small,"tga",0)
tback:=image_decode(tga)
println(image_diff(small,tback))
bmp:=image_encode(small,"bmp",0)
println(image_diff(small,image_decode(bmp)))
jpg:=image_encode(small,"jpg",75)
jimg:=image_decode(jpg)
println(image_width(jimg),image_height(jimg))
println(image_diff(small,jimg)>0)
println(image_diff(img,small))
println(len(image_encode(small,"bogus",0))==0)
image_free(img)image_free(small)image_free(back)image_free(tback)image_free(jimg)`, raw)
	want := "2 2 4\n16\n0\n0\n0\n2 2\ntrue\n-1\ntrue\n"
	if got := runNative(t, src); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// TestImageDiff checks the change-gate metric: identical is 0, a uniform
// per-sample shift gives that shift, mismatched dimensions give -1.
func TestImageDiff(t *testing.T) {
	a := solidTGA(2, 2, 10, 20, 30, 40)
	b := solidTGA(2, 2, 20, 30, 40, 50) // every RGBA sample +10
	src := imageSrc(t, `
ia:=image_decode(f0)
ib:=image_decode(f1)
println(image_diff(ia,ia))
println(image_diff(ia,ib))
println(image_diff(ia,0))
image_free(ia)image_free(ib)`, a, b)
	want := "0\n10\n-1\n"
	if got := runNative(t, src); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// TestImageDecodeFailures: garbage in, 0 handle out; bad handles read as 0.
func TestImageDecodeFailures(t *testing.T) {
	src := `func main(){
println(image_decode(bytes("not an image")))
println(image_decode(bytes("")))
println(image_width(0),image_height(0),image_channels(0))
println(len(image_pixels(0)))
println(len(image_encode(0,"png",0)))
println(image_resize(0,1,1))
println(image_diff(0,0))
}`
	want := "0\n0\n0 0 0\n0\n0\n0\n-1\n"
	if got := runNative(t, src); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// TestImageJpegQuality: a real JPEG decodes and the quality arg is honored
// (higher quality -> larger file for the same image).
func TestImageJpegQuality(t *testing.T) {
	raw := solidTGA(8, 8, 200, 100, 50, 255)
	src := imageSrc(t, `
img:=image_decode(f0)
q10:=image_encode(img,"jpeg",10)
q95:=image_encode(img,"jpeg",95)
println(len(q10)<len(q95))
println(len(image_encode(img,"jpeg",0))>0)
image_free(img)`, raw)
	if got := runNative(t, src); got != "true\ntrue\n" {
		t.Fatalf("got %q", got)
	}
}

// TestImageDecodePNG verifies the decoder handles a real PNG produced by Go's
// own image/png — the stb PNG path (with its bundled inflate) end to end.
func TestImageDecodePNG(t *testing.T) {
	m := image.NewRGBA(image.Rect(0, 0, 1, 1))
	m.Set(0, 0, color.RGBA{R: 255, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, m); err != nil {
		t.Fatal(err)
	}
	src := imageSrc(t, `
img:=image_decode(f0)
println(image_width(img),image_height(img))
px:=image_pixels(img)
println(byte_at(px,0),byte_at(px,1),byte_at(px,2))
image_free(img)`, buf.Bytes())
	got := runNative(t, src)
	fields := strings.Fields(got)
	if len(fields) != 5 {
		t.Fatalf("unexpected output %q", got)
	}
	if fields[0] != "1" || fields[1] != "1" {
		t.Fatalf("bad geometry: %q", got)
	}
	// pixel must be red: R high, G/B low
	r, _ := strconv.Atoi(fields[2])
	g, _ := strconv.Atoi(fields[3])
	b, _ := strconv.Atoi(fields[4])
	if r < 200 || g > 60 || b > 60 {
		t.Fatalf("expected red pixel, got %q", got)
	}
}
