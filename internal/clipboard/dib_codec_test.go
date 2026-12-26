package clipboard

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/png"
	"testing"
)

func mustDecodePNG(t *testing.T, data []byte) image.Image {
	t.Helper()
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("解码输出 PNG 失败: %v", err)
	}
	return img
}

func pixelNRGBA(img image.Image, x, y int) color.NRGBA {
	return color.NRGBAModel.Convert(img.At(x, y)).(color.NRGBA)
}

// TestDecodeDIB32TopDownChromium 模拟 Electron / Chromium / QQNT 写入的负高度自顶向下 32 位 DIB。
// 旧版 golang.design/x/clipboard 在 biHeight < 0 时循环 0 次、输出全空透明图。
func TestDecodeDIB32TopDownChromium(t *testing.T) {
	const w, h = 5, 4
	raw := make([]byte, 40+w*h*4)
	binary.LittleEndian.PutUint32(raw[0:4], 40)
	binary.LittleEndian.PutUint32(raw[4:8], uint32(w))
	negH := int32(-h)
	binary.LittleEndian.PutUint32(raw[8:12], uint32(negH)) // 负高度 = top-down
	binary.LittleEndian.PutUint16(raw[12:14], 1)
	binary.LittleEndian.PutUint16(raw[14:16], 32)
	binary.LittleEndian.PutUint32(raw[16:20], biRGB)

	// 自顶向下存储：row 0 即图像顶部 y=0。
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			off := 40 + (y*w+x)*4
			raw[off+0] = uint8(30 + x*10)  // B
			raw[off+1] = uint8(80 + y*20)  // G
			raw[off+2] = uint8(180 + x*5)  // R
			raw[off+3] = uint8(200 + y*10) // A（含半透明像素）
		}
	}

	pngOut, err := decodeDIBToPNG(raw)
	if err != nil {
		t.Fatalf("decodeDIBToPNG: %v", err)
	}
	img := mustDecodePNG(t, pngOut)
	if img.Bounds().Dx() != w || img.Bounds().Dy() != h {
		t.Fatalf("尺寸错误: %v", img.Bounds())
	}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			got := pixelNRGBA(img, x, y)
			want := color.NRGBA{
				R: uint8(180 + x*5),
				G: uint8(80 + y*20),
				B: uint8(30 + x*10),
				A: uint8(200 + y*10),
			}
			if got != want {
				t.Fatalf("像素 (%d,%d) = %+v, 期望 %+v", x, y, got, want)
			}
		}
	}
}

// TestDecodeDIB32GDIZeroAlpha 模拟原生 GDI BitBlt 32 位截图：RGB 有颜色但 Alpha 字节全为 0。
// 旧版写入 image.RGBA 后会被 Go image/png 把所有 R/G/B 全部清零成空白透明图。
func TestDecodeDIB32GDIZeroAlpha(t *testing.T) {
	const w, h = 4, 3
	raw := make([]byte, 124+w*h*4)
	binary.LittleEndian.PutUint32(raw[0:4], 124) // BITMAPV5HEADER
	binary.LittleEndian.PutUint32(raw[4:8], uint32(w))
	binary.LittleEndian.PutUint32(raw[8:12], uint32(h)) // 正高度 = bottom-up
	binary.LittleEndian.PutUint16(raw[12:14], 1)
	binary.LittleEndian.PutUint16(raw[14:16], 32)
	binary.LittleEndian.PutUint32(raw[16:20], biRGB)
	binary.LittleEndian.PutUint32(raw[40:44], 0x00FF0000)
	binary.LittleEndian.PutUint32(raw[44:48], 0x0000FF00)
	binary.LittleEndian.PutUint32(raw[48:52], 0x000000FF)
	binary.LittleEndian.PutUint32(raw[52:56], 0xFF000000)

	// bottom-up：第 0 行对应图像底部 y = h-1；所有 Alpha 刻意留 0。
	for row := 0; row < h; row++ {
		y := h - 1 - row
		for x := 0; x < w; x++ {
			off := 124 + (row*w+x)*4
			raw[off+0] = uint8(10 + y) // B
			raw[off+1] = uint8(90 + x) // G
			raw[off+2] = uint8(220)    // R
			raw[off+3] = 0x00          // GDI 未初始化 Alpha
		}
	}

	pngOut, err := decodeDIBToPNG(raw)
	if err != nil {
		t.Fatalf("decodeDIBToPNG: %v", err)
	}
	img := mustDecodePNG(t, pngOut)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			got := pixelNRGBA(img, x, y)
			want := color.NRGBA{R: 220, G: uint8(90 + x), B: uint8(10 + y), A: 0xFF}
			if got != want {
				t.Fatalf("GDI 零 Alpha 像素 (%d,%d) = %+v, 期望 %+v", x, y, got, want)
			}
		}
	}
}

// TestDecodeDIB24OddWidthPadding 验证 24 位 DIB（含奇数宽度行对齐填充）能正常转 PNG。
// 旧版对 BitCount != 32 直接返回 errUnsupported。
func TestDecodeDIB24OddWidthPadding(t *testing.T) {
	const w, h = 5, 3 // 每行 5*3=15 字节，按 4 字节对齐补 1 字节 -> stride = 16
	const stride = 16
	raw := make([]byte, 40+stride*h)
	binary.LittleEndian.PutUint32(raw[0:4], 40)
	binary.LittleEndian.PutUint32(raw[4:8], uint32(w))
	binary.LittleEndian.PutUint32(raw[8:12], uint32(h))
	binary.LittleEndian.PutUint16(raw[12:14], 1)
	binary.LittleEndian.PutUint16(raw[14:16], 24)
	binary.LittleEndian.PutUint32(raw[16:20], biRGB)

	for row := 0; row < h; row++ {
		y := h - 1 - row
		for x := 0; x < w; x++ {
			off := 40 + row*stride + x*3
			raw[off+0] = uint8(40 + x)
			raw[off+1] = uint8(120 + y)
			raw[off+2] = uint8(250 - x*10)
		}
		raw[40+row*stride+15] = 0xAA // 行尾填充垃圾字节，不应污染下一行
	}

	pngOut, err := decodeDIBToPNG(raw)
	if err != nil {
		t.Fatalf("decodeDIBToPNG 24-bit: %v", err)
	}
	img := mustDecodePNG(t, pngOut)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			got := pixelNRGBA(img, x, y)
			want := color.NRGBA{R: uint8(250 - x*10), G: uint8(120 + y), B: uint8(40 + x), A: 0xFF}
			if got != want {
				t.Fatalf("24-bit 像素 (%d,%d) = %+v, 期望 %+v", x, y, got, want)
			}
		}
	}
}

// TestDecodeDIBV5SynthesizedDuplicateBitfields 验证 Windows GDI 合成 CF_DIBV5(BI_BITFIELDS)
// 在 124 字节头后附加 12 字节重复 RGB 掩码时不会产生 3 像素偏移。
func TestDecodeDIBV5SynthesizedDuplicateBitfields(t *testing.T) {
	const w, h = 4, 2
	imageBytes := w * h * 4
	raw := make([]byte, 124+12+imageBytes)
	binary.LittleEndian.PutUint32(raw[0:4], 124)
	binary.LittleEndian.PutUint32(raw[4:8], uint32(w))
	binary.LittleEndian.PutUint32(raw[8:12], uint32(h))
	binary.LittleEndian.PutUint16(raw[12:14], 1)
	binary.LittleEndian.PutUint16(raw[14:16], 32)
	binary.LittleEndian.PutUint32(raw[16:20], biBitfields)
	binary.LittleEndian.PutUint32(raw[40:44], 0x00FF0000)
	binary.LittleEndian.PutUint32(raw[44:48], 0x0000FF00)
	binary.LittleEndian.PutUint32(raw[48:52], 0x000000FF)
	// 124..136 放置重复掩码（模拟 Windows 合成器行为）
	binary.LittleEndian.PutUint32(raw[124:128], 0x00FF0000)
	binary.LittleEndian.PutUint32(raw[128:132], 0x0000FF00)
	binary.LittleEndian.PutUint32(raw[132:136], 0x000000FF)

	// 像素从 136 开始
	for i := 0; i < w*h; i++ {
		off := 136 + i*4
		raw[off+0] = 0x11
		raw[off+1] = 0x22
		raw[off+2] = 0x33
		raw[off+3] = 0x00 // BI_BITFIELDS 且 aMask==0 应强制 A=0xFF
	}

	pngOut, err := decodeDIBToPNG(raw)
	if err != nil {
		t.Fatalf("decodeDIBToPNG synthesized V5: %v", err)
	}
	img := mustDecodePNG(t, pngOut)
	got := pixelNRGBA(img, 0, h-1)
	want := color.NRGBA{R: 0x33, G: 0x22, B: 0x11, A: 0xFF}
	if got != want {
		t.Fatalf("首像素错位: got %+v, want %+v", got, want)
	}
}

// TestEncodeDecodeDIBV5RoundTripWithSemiAlpha 验证带半透明像素的 PNG 转为 DIBV5 再读回像素无损。
func TestEncodeDecodeDIBV5RoundTripWithSemiAlpha(t *testing.T) {
	src := image.NewNRGBA(image.Rect(0, 0, 6, 4))
	for y := 0; y < 4; y++ {
		for x := 0; x < 6; x++ {
			src.SetNRGBA(x, y, color.NRGBA{
				R: uint8(40 * x),
				G: uint8(60 * y),
				B: 173,
				A: uint8(50 + 40*y), // 半透明值，旧版 uint8(r) 低位截断会花屏
			})
		}
	}
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, src); err != nil {
		t.Fatal(err)
	}

	dib, err := encodePNGToDIBV5(pngBuf.Bytes())
	if err != nil {
		t.Fatalf("encodePNGToDIBV5: %v", err)
	}
	roundPNG, err := decodeDIBToPNG(dib)
	if err != nil {
		t.Fatalf("decodeDIBToPNG: %v", err)
	}
	gotImg := mustDecodePNG(t, roundPNG)
	for y := 0; y < 4; y++ {
		for x := 0; x < 6; x++ {
			got := pixelNRGBA(gotImg, x, y)
			want := src.NRGBAAt(x, y)
			if got != want {
				t.Fatalf("roundtrip (%d,%d) = %+v, want %+v", x, y, got, want)
			}
		}
	}
}

// TestExtractValidPNGTrimsTrailingPadding 验证剪贴板 "PNG" HGLOBAL 尾部冗余零字节会被安全裁掉。
func TestExtractValidPNGTrimsTrailingPadding(t *testing.T) {
	src := image.NewNRGBA(image.Rect(0, 0, 2, 2))
	src.SetNRGBA(0, 0, color.NRGBA{R: 12, G: 34, B: 56, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, src); err != nil {
		t.Fatal(err)
	}
	cleanLen := buf.Len()
	padded := append(append([]byte(nil), buf.Bytes()...), 0, 0, 0, 0, 0)

	got, ok := extractValidPNG(padded)
	if !ok {
		t.Fatal("extractValidPNG 应识别有效 PNG")
	}
	if len(got) != cleanLen {
		t.Fatalf("期望裁剪后长度 %d，实际 %d", cleanLen, len(got))
	}
}

// TestDecodeDIBRejectsMalformedInput 验证畸形/截断头部不会 panic。
func TestDecodeDIBRejectsMalformedInput(t *testing.T) {
	cases := [][]byte{
		nil,
		{1, 2, 3},
		make([]byte, 40), // size=0
	}
	// 伪造超大尺寸或被截断像素的数据
	truncated := make([]byte, 44)
	binary.LittleEndian.PutUint32(truncated[0:4], 40)
	binary.LittleEndian.PutUint32(truncated[4:8], 100)
	binary.LittleEndian.PutUint32(truncated[8:12], 100)
	binary.LittleEndian.PutUint16(truncated[12:14], 1)
	binary.LittleEndian.PutUint16(truncated[14:16], 32)
	cases = append(cases, truncated)

	for i, c := range cases {
		if _, err := decodeDIBToPNG(c); err == nil {
			t.Fatalf("case %d 畸形输入应返回错误", i)
		}
	}
}
