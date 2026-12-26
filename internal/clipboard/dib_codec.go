package clipboard

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math/bits"

	"golang.org/x/image/bmp"
)

// Win32 DIB 压缩常量。
const (
	biRGB            uint32 = 0
	biRLE8           uint32 = 1
	biRLE4           uint32 = 2
	biBitfields      uint32 = 3
	biJPEG           uint32 = 4
	biPNG            uint32 = 5
	biAlphaBitfields uint32 = 6
)

// maxDIBDimension 限制单边最大像素尺寸，防止异常剪贴板头触发超大内存分配。
const maxDIBDimension = 32768

// pngMagic 是标准 8 字节 PNG 文件签名。
var pngMagic = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}

// extractValidPNG 校验并提取一段合法的 PNG 数据。
// 部分 Windows 应用向剪贴板写入 "PNG" 格式时，HGLOBAL 末尾可能带有少量对齐零字节，
// 这里定位 IEND 块末尾并精确截断，保证后续哈希稳定且无冗余尾部。
func extractValidPNG(raw []byte) ([]byte, bool) {
	if len(raw) < 24 || !bytes.Equal(raw[:len(pngMagic)], pngMagic) {
		return nil, false
	}
	// 按 PNG chunk 结构顺序扫描到 IEND，既校验结构完整又能精确裁剪尾部填充字节。
	pos := len(pngMagic)
	for pos+12 <= len(raw) {
		chunkLen := int(binary.BigEndian.Uint32(raw[pos : pos+4]))
		if chunkLen < 0 || pos+12+chunkLen > len(raw) {
			break
		}
		chunkType := string(raw[pos+4 : pos+8])
		pos += 12 + chunkLen
		if chunkType == "IEND" {
			trimmed := raw[:pos]
			if _, err := png.DecodeConfig(bytes.NewReader(trimmed)); err != nil {
				return nil, false
			}
			out := make([]byte, len(trimmed))
			copy(out, trimmed)
			return out, true
		}
	}
	// 兜底：交给标准库校验。
	if _, err := png.DecodeConfig(bytes.NewReader(raw)); err != nil {
		return nil, false
	}
	out := make([]byte, len(raw))
	copy(out, raw)
	return out, true
}

// dibHeader 汇总解析后的 BITMAPINFOHEADER / BITMAPV4HEADER / BITMAPV5HEADER 关键字段。
type dibHeader struct {
	size        uint32
	width       int
	height      int  // 绝对值高度（恒 > 0）
	topDown     bool // biHeight < 0（Electron / Chromium / QQNT 常用自顶向下位图）
	planes      uint16
	bitCount    uint16
	compression uint32
	sizeImage   uint32
	clrUsed     uint32
	rMask       uint32
	gMask       uint32
	bMask       uint32
	aMask       uint32
	hasAlphaMsk bool
	profileData uint32
	profileSize uint32
}

func parseDIBHeader(raw []byte) (dibHeader, error) {
	if len(raw) < 12 {
		return dibHeader{}, errors.New("DIB 数据过短")
	}
	size := binary.LittleEndian.Uint32(raw[0:4])
	if int(size) > len(raw) {
		return dibHeader{}, fmt.Errorf("DIB 头部声明长度 %d 超出缓冲区 %d", size, len(raw))
	}

	// 兼容极少见的 OS/2 BITMAPCOREHEADER（12 字节）。
	if size == 12 {
		w := int(binary.LittleEndian.Uint16(raw[4:6]))
		h := int(binary.LittleEndian.Uint16(raw[6:8]))
		planes := binary.LittleEndian.Uint16(raw[8:10])
		bc := binary.LittleEndian.Uint16(raw[10:12])
		if w <= 0 || h <= 0 || w > maxDIBDimension || h > maxDIBDimension {
			return dibHeader{}, fmt.Errorf("非法 CORE DIB 尺寸: %dx%d", w, h)
		}
		return dibHeader{
			size:     size,
			width:    w,
			height:   h,
			planes:   planes,
			bitCount: bc,
		}, nil
	}

	if size < 40 || len(raw) < 40 {
		return dibHeader{}, fmt.Errorf("不支持的 DIB 头部大小: %d", size)
	}

	rawW := int32(binary.LittleEndian.Uint32(raw[4:8]))
	rawH := int32(binary.LittleEndian.Uint32(raw[8:12]))
	// 防止 int32 最小值取负溢出。
	if rawW <= 0 || rawH == 0 || rawH == -2147483648 {
		return dibHeader{}, fmt.Errorf("非法 DIB 宽高: %dx%d", rawW, rawH)
	}
	topDown := rawH < 0
	absH := int(rawH)
	if topDown {
		absH = -absH
	}
	w := int(rawW)
	if w > maxDIBDimension || absH > maxDIBDimension {
		return dibHeader{}, fmt.Errorf("DIB 尺寸过大: %dx%d", w, absH)
	}
	if int64(w)*int64(absH) > 64*1024*1024 {
		return dibHeader{}, fmt.Errorf("DIB 像素总量超限: %dx%d", w, absH)
	}

	hdr := dibHeader{
		size:        size,
		width:       w,
		height:      absH,
		topDown:     topDown,
		planes:      binary.LittleEndian.Uint16(raw[12:14]),
		bitCount:    binary.LittleEndian.Uint16(raw[14:16]),
		compression: binary.LittleEndian.Uint32(raw[16:20]),
		sizeImage:   binary.LittleEndian.Uint32(raw[20:24]),
		clrUsed:     binary.LittleEndian.Uint32(raw[32:36]),
	}

	// V2(52) / V3(56) / V4(108) / V5(124) 在头部内携带掩码。
	if size >= 52 {
		hdr.rMask = binary.LittleEndian.Uint32(raw[40:44])
		hdr.gMask = binary.LittleEndian.Uint32(raw[44:48])
		hdr.bMask = binary.LittleEndian.Uint32(raw[48:52])
	}
	if size >= 56 {
		hdr.aMask = binary.LittleEndian.Uint32(raw[52:56])
		hdr.hasAlphaMsk = true
	}
	if size >= 124 {
		hdr.profileData = binary.LittleEndian.Uint32(raw[112:116])
		hdr.profileSize = binary.LittleEndian.Uint32(raw[116:120])
	}
	return hdr, nil
}

// decodeDIBToPNG 把 Windows 剪贴板中的 CF_DIB 或 CF_DIBV5 内存块解码并无损编码为 PNG。
//
// 兼容以下所有常见及边缘情形：
//   - Electron / Chromium / QQNT 写入的负高度自顶向下（top-down）32 位位图；
//   - 原生 GDI BitBlt 产生的 Alpha 字节全为 0 的 32 位位图（自动恢复不透明，避免被编成全透明空图）；
//   - 带真实半透明圆角/阴影的 32 位位图（保留精确 Alpha）；
//   - 24 位 BGR 位图（含非 4 字节对齐宽度的行填充）；
//   - 16 位（555 / 565 / 自定义掩码）与 8/4/1 位调色板位图；
//   - BI_BITFIELDS（含 40 字节头后跟掩码，以及 Windows 合成 124 字节 DIBV5 后附带重复 12 字节掩码的怪癖）；
//   - BI_PNG 内嵌 PNG 数据与 RLE 压缩位图。
func decodeDIBToPNG(raw []byte) ([]byte, error) {
	hdr, err := parseDIBHeader(raw)
	if err != nil {
		return nil, err
	}

	// 内嵌 PNG（BI_PNG）：直接提取原始 PNG 数据，无需重编码。
	if hdr.compression == biPNG {
		if pngBytes, ok := extractValidPNG(raw[hdr.size:]); ok {
			return pngBytes, nil
		}
		if idx := bytes.Index(raw, pngMagic); idx >= 0 {
			if pngBytes, ok := extractValidPNG(raw[idx:]); ok {
				return pngBytes, nil
			}
		}
		return nil, errors.New("BI_PNG DIB 中未找到合法 PNG 数据")
	}

	// RLE8 / RLE4 压缩位图：拼装 14 字节 BMP 文件头后交给 golang.org/x/image/bmp 解码。
	if hdr.compression == biRLE8 || hdr.compression == biRLE4 {
		return decodeRLEDIBViaBMP(raw, hdr)
	}

	if hdr.compression != biRGB && hdr.compression != biBitfields && hdr.compression != biAlphaBitfields {
		return nil, fmt.Errorf("不支持的 DIB 压缩格式: %d", hdr.compression)
	}

	img, err := decodeDIBImage(raw, hdr)
	if err != nil {
		return nil, err
	}

	var out bytes.Buffer
	if err := png.Encode(&out, img); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func decodeDIBImage(raw []byte, hdr dibHeader) (image.Image, error) {
	switch hdr.bitCount {
	case 32:
		return decodeDIB32(raw, hdr)
	case 24:
		return decodeDIB24(raw, hdr)
	case 16:
		return decodeDIB16(raw, hdr)
	case 8, 4, 1:
		return decodeDIBPaletted(raw, hdr)
	default:
		return nil, fmt.Errorf("不支持的 DIB 位深: %d", hdr.bitCount)
	}
}

// resolveMasksAndOffset 计算 16/32 位位图的颜色掩码与像素起始偏移。
func resolveMasksAndOffset(raw []byte, hdr dibHeader, imageBytes int) (offset int, rMask, gMask, bMask, aMask uint32, err error) {
	offset = int(hdr.size)
	rMask, gMask, bMask, aMask = hdr.rMask, hdr.gMask, hdr.bMask, hdr.aMask

	switch hdr.compression {
	case biRGB:
		if hdr.bitCount == 32 {
			rMask, gMask, bMask = 0x00FF0000, 0x0000FF00, 0x000000FF
			// BI_RGB 下头部若未显式给出 AlphaMask，暂置 0，后续通过像素扫描自动判断是否为真 Alpha。
		} else if hdr.bitCount == 16 {
			rMask, gMask, bMask = 0x7C00, 0x03E0, 0x001F
			aMask = 0
		}
		if hdr.clrUsed > 0 {
			offset += int(hdr.clrUsed) * 4
		}

	case biBitfields, biAlphaBitfields:
		if hdr.size == 40 {
			maskCount := 3
			if hdr.compression == biAlphaBitfields {
				maskCount = 4
			}
			if offset+maskCount*4 > len(raw) {
				return 0, 0, 0, 0, 0, errors.New("DIB 缺少 BITFIELDS 掩码数据")
			}
			rMask = binary.LittleEndian.Uint32(raw[offset : offset+4])
			gMask = binary.LittleEndian.Uint32(raw[offset+4 : offset+8])
			bMask = binary.LittleEndian.Uint32(raw[offset+8 : offset+12])
			if maskCount == 4 {
				aMask = binary.LittleEndian.Uint32(raw[offset+12 : offset+16])
			}
			offset += maskCount * 4
		} else {
			if hdr.clrUsed > 0 {
				offset += int(hdr.clrUsed) * 4
			}
			// Windows GDI 从 CF_BITMAP / CF_DIB 自动合成 CF_DIBV5（size=124, BI_BITFIELDS）时，
			// 会在 124 字节头之后额外再放 3 个 DWORD（12 字节）的重复 RGB 掩码。
			// 通过总字节数与掩码值双重比对精确跳过，避免图像向左错位 3 个像素。
			if offset+12+imageBytes <= len(raw) && len(raw) >= offset+12+imageBytes+int(hdr.profileSize) {
				if len(raw) != offset+imageBytes && len(raw) != offset+imageBytes+int(hdr.profileSize) {
					m0 := binary.LittleEndian.Uint32(raw[offset : offset+4])
					m1 := binary.LittleEndian.Uint32(raw[offset+4 : offset+8])
					m2 := binary.LittleEndian.Uint32(raw[offset+8 : offset+12])
					if m0 == rMask && m1 == gMask && m2 == bMask {
						offset += 12
					}
				}
			}
		}
	}

	// 若 ICC Profile 罕见地放置在头部与像素数组之间，跳过该段。
	if hdr.profileSize > 0 && hdr.profileData == uint32(offset) && offset+int(hdr.profileSize)+imageBytes <= len(raw) {
		offset += int(hdr.profileSize)
	}

	if rMask == 0 && gMask == 0 && bMask == 0 {
		if hdr.bitCount == 32 {
			rMask, gMask, bMask = 0x00FF0000, 0x0000FF00, 0x000000FF
		} else {
			rMask, gMask, bMask = 0x7C00, 0x03E0, 0x001F
		}
	}

	if offset < 0 || offset+imageBytes > len(raw) {
		return 0, 0, 0, 0, 0, fmt.Errorf("DIB 像素数据越界: offset=%d need=%d have=%d", offset, imageBytes, len(raw))
	}
	return offset, rMask, gMask, bMask, aMask, nil
}

// extractMaskedChannel 按位掩码从像素值提取通道并线性缩放到 0..255。
func extractMaskedChannel(px, mask uint32) uint8 {
	if mask == 0 {
		return 0
	}
	shift := bits.TrailingZeros32(mask)
	shiftedMask := mask >> shift
	val := (px & mask) >> shift
	if shiftedMask == 0xFF {
		return uint8(val)
	}
	if shiftedMask > 0xFF {
		// 超过 8 位的掩码取高 8 位。
		highShift := bits.Len32(shiftedMask) - 8
		return uint8(val >> highShift)
	}
	return uint8((val*255 + shiftedMask/2) / shiftedMask)
}

func decodeDIB32(raw []byte, hdr dibHeader) (image.Image, error) {
	stride := hdr.width * 4
	imageBytes := stride * hdr.height
	offset, rMask, gMask, bMask, aMask, err := resolveMasksAndOffset(raw, hdr, imageBytes)
	if err != nil {
		return nil, err
	}

	img := image.NewNRGBA(image.Rect(0, 0, hdr.width, hdr.height))

	// 判断第 4 通道语义：
	// 1. BI_BITFIELDS 且 aMask == 0：规范明确定义为 BGRX（无透明通道），Alpha 恒为 255；
	// 2. BI_RGB 且未声明 aMask：Chromium/Electron/QQNT 常以 BI_RGB 写 BGRA（闲置高位字节实为 Alpha），
	//    而原生 GDI BitBlt 截图同样是 BI_RGB，但高位字节全为 0。
	// 3. 即使声明了 aMask != 0，部分 GDI 转换路径仍会产出「RGB 非零但 Alpha 全 0」的位图。
	// 因此：只要存在有效 Alpha 掩码（或 BI_RGB 的闲置通道），先按该掩码读取 Alpha；
	// 若整张图所有像素 Alpha 全为 0，则判定为 GDI 未初始化 Alpha 通道，统一修正为 255（不透明）。
	effectiveAMask := aMask
	if effectiveAMask == 0 && hdr.compression == biRGB {
		effectiveAMask = ^(rMask | gMask | bMask)
	}

	standardBGRA := rMask == 0x00FF0000 && gMask == 0x0000FF00 && bMask == 0x000000FF &&
		(effectiveAMask == 0xFF000000 || effectiveAMask == 0)

	anyNonZeroAlpha := false
	for row := 0; row < hdr.height; row++ {
		dstY := hdr.height - 1 - row
		if hdr.topDown {
			dstY = row
		}
		srcRow := raw[offset+row*stride : offset+(row+1)*stride]
		dstRow := img.Pix[dstY*img.Stride : dstY*img.Stride+hdr.width*4]

		if standardBGRA {
			for x := 0; x < hdr.width; x++ {
				si := x * 4
				di := x * 4
				b := srcRow[si+0]
				g := srcRow[si+1]
				r := srcRow[si+2]
				a := uint8(0xFF)
				if effectiveAMask != 0 {
					a = srcRow[si+3]
					if a != 0 {
						anyNonZeroAlpha = true
					}
				} else {
					anyNonZeroAlpha = true
				}
				dstRow[di+0] = r
				dstRow[di+1] = g
				dstRow[di+2] = b
				dstRow[di+3] = a
			}
		} else {
			for x := 0; x < hdr.width; x++ {
				px := binary.LittleEndian.Uint32(srcRow[x*4 : x*4+4])
				r := extractMaskedChannel(px, rMask)
				g := extractMaskedChannel(px, gMask)
				b := extractMaskedChannel(px, bMask)
				a := uint8(0xFF)
				if effectiveAMask != 0 {
					a = extractMaskedChannel(px, effectiveAMask)
					if a != 0 {
						anyNonZeroAlpha = true
					}
				} else {
					anyNonZeroAlpha = true
				}
				di := x * 4
				dstRow[di+0] = r
				dstRow[di+1] = g
				dstRow[di+2] = b
				dstRow[di+3] = a
			}
		}
	}

	// GDI 32 位位图的全零 Alpha 修复：全部像素 Alpha==0 时统一恢复为不透明 0xFF。
	if !anyNonZeroAlpha {
		pix := img.Pix
		for i := 3; i < len(pix); i += 4 {
			pix[i] = 0xFF
		}
	}

	return img, nil
}

func decodeDIB24(raw []byte, hdr dibHeader) (image.Image, error) {
	// Windows DIB 每行字节数按 4 字节向上取整对齐。
	stride := (hdr.width*3 + 3) &^ 3
	imageBytes := stride * hdr.height
	offset := int(hdr.size) + int(hdr.clrUsed)*4
	if hdr.profileSize > 0 && hdr.profileData == uint32(offset) && offset+int(hdr.profileSize)+imageBytes <= len(raw) {
		offset += int(hdr.profileSize)
	}
	if offset < 0 || offset+imageBytes > len(raw) {
		return nil, fmt.Errorf("24 位 DIB 像素数据越界: offset=%d need=%d have=%d", offset, imageBytes, len(raw))
	}

	img := image.NewNRGBA(image.Rect(0, 0, hdr.width, hdr.height))
	for row := 0; row < hdr.height; row++ {
		dstY := hdr.height - 1 - row
		if hdr.topDown {
			dstY = row
		}
		srcRow := raw[offset+row*stride : offset+(row+1)*stride]
		dstRow := img.Pix[dstY*img.Stride : dstY*img.Stride+hdr.width*4]
		for x := 0; x < hdr.width; x++ {
			si := x * 3
			di := x * 4
			dstRow[di+0] = srcRow[si+2] // R
			dstRow[di+1] = srcRow[si+1] // G
			dstRow[di+2] = srcRow[si+0] // B
			dstRow[di+3] = 0xFF
		}
	}
	return img, nil
}

func decodeDIB16(raw []byte, hdr dibHeader) (image.Image, error) {
	stride := (hdr.width*2 + 3) &^ 3
	imageBytes := stride * hdr.height
	offset, rMask, gMask, bMask, aMask, err := resolveMasksAndOffset(raw, hdr, imageBytes)
	if err != nil {
		return nil, err
	}

	img := image.NewNRGBA(image.Rect(0, 0, hdr.width, hdr.height))
	anyNonZeroAlpha := aMask == 0
	for row := 0; row < hdr.height; row++ {
		dstY := hdr.height - 1 - row
		if hdr.topDown {
			dstY = row
		}
		srcRow := raw[offset+row*stride : offset+(row+1)*stride]
		dstRow := img.Pix[dstY*img.Stride : dstY*img.Stride+hdr.width*4]
		for x := 0; x < hdr.width; x++ {
			px := uint32(binary.LittleEndian.Uint16(srcRow[x*2 : x*2+2]))
			di := x * 4
			dstRow[di+0] = extractMaskedChannel(px, rMask)
			dstRow[di+1] = extractMaskedChannel(px, gMask)
			dstRow[di+2] = extractMaskedChannel(px, bMask)
			if aMask != 0 {
				a := extractMaskedChannel(px, aMask)
				if a != 0 {
					anyNonZeroAlpha = true
				}
				dstRow[di+3] = a
			} else {
				dstRow[di+3] = 0xFF
			}
		}
	}
	if !anyNonZeroAlpha {
		for i := 3; i < len(img.Pix); i += 4 {
			img.Pix[i] = 0xFF
		}
	}
	return img, nil
}

func decodeDIBPaletted(raw []byte, hdr dibHeader) (image.Image, error) {
	entrySize := 4
	if hdr.size == 12 {
		entrySize = 3 // BITMAPCOREHEADER 使用 RGBTRIPLE
	}
	numColors := int(hdr.clrUsed)
	maxColors := 1 << hdr.bitCount
	if numColors <= 0 || numColors > maxColors {
		numColors = maxColors
	}
	paletteBytes := numColors * entrySize
	offset := int(hdr.size) + paletteBytes
	if offset > len(raw) {
		return nil, errors.New("调色板 DIB 数据不足")
	}

	palette := make([]color.NRGBA, numColors)
	palData := raw[hdr.size:offset]
	for i := 0; i < numColors; i++ {
		p := palData[i*entrySize:]
		palette[i] = color.NRGBA{R: p[2], G: p[1], B: p[0], A: 0xFF}
	}

	stride := ((hdr.width*int(hdr.bitCount) + 31) / 32) * 4
	imageBytes := stride * hdr.height
	if offset+imageBytes > len(raw) {
		return nil, fmt.Errorf("调色板 DIB 像素越界: offset=%d need=%d have=%d", offset, imageBytes, len(raw))
	}

	img := image.NewNRGBA(image.Rect(0, 0, hdr.width, hdr.height))
	for row := 0; row < hdr.height; row++ {
		dstY := hdr.height - 1 - row
		if hdr.topDown {
			dstY = row
		}
		srcRow := raw[offset+row*stride : offset+(row+1)*stride]
		dstRow := img.Pix[dstY*img.Stride : dstY*img.Stride+hdr.width*4]
		for x := 0; x < hdr.width; x++ {
			var idx int
			switch hdr.bitCount {
			case 8:
				idx = int(srcRow[x])
			case 4:
				b := srcRow[x/2]
				if x%2 == 0 {
					idx = int(b >> 4)
				} else {
					idx = int(b & 0x0F)
				}
			case 1:
				b := srcRow[x/8]
				idx = int((b >> (7 - uint(x%8))) & 1)
			}
			var c color.NRGBA
			if idx >= 0 && idx < len(palette) {
				c = palette[idx]
			} else {
				c = color.NRGBA{A: 0xFF}
			}
			di := x * 4
			dstRow[di+0] = c.R
			dstRow[di+1] = c.G
			dstRow[di+2] = c.B
			dstRow[di+3] = c.A
		}
	}
	return img, nil
}

func decodeRLEDIBViaBMP(raw []byte, hdr dibHeader) ([]byte, error) {
	const fileHeaderLen = 14
	entrySize := 4
	numColors := int(hdr.clrUsed)
	if numColors == 0 && hdr.bitCount <= 8 {
		numColors = 1 << hdr.bitCount
	}
	pixelOffset := fileHeaderLen + int(hdr.size) + numColors*entrySize
	totalSize := fileHeaderLen + len(raw)

	var bmpBuf bytes.Buffer
	bmpBuf.Grow(totalSize)
	bmpBuf.WriteByte('B')
	bmpBuf.WriteByte('M')
	_ = binary.Write(&bmpBuf, binary.LittleEndian, uint32(totalSize))
	_ = binary.Write(&bmpBuf, binary.LittleEndian, uint32(0))
	_ = binary.Write(&bmpBuf, binary.LittleEndian, uint32(pixelOffset))
	bmpBuf.Write(raw)

	img, err := bmp.Decode(&bmpBuf)
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	if err := png.Encode(&out, img); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// encodePNGToDIBV5 将 PNG 图像编码为标准 124 字节 BITMAPV5HEADER + 32 位自底向上 BGRA 字节块，
// 供写入 Windows CF_DIBV5 剪贴板（系统同时会由此自动合成 CF_DIB 与 CF_BITMAP 兼容传统应用）。
//
// 注意：img.At(x,y).RGBA() 返回 16 位 [0..0xffff] 预乘值；这里转为非预乘 8 位通道写入，
// 修复 golang.design/x/clipboard 直接 uint8(r) 截断低 8 位导致半透明像素花屏的 bug。
func encodePNGToDIBV5(pngData []byte) ([]byte, error) {
	img, err := png.Decode(bytes.NewReader(pngData))
	if err != nil {
		return nil, fmt.Errorf("解码 PNG 失败: %w", err)
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return nil, errors.New("空 PNG 图像")
	}

	const headerSize = 124
	imageSize := w * h * 4
	out := make([]byte, headerSize+imageSize)

	// BITMAPV5HEADER（124 字节，小端序）
	binary.LittleEndian.PutUint32(out[0:4], headerSize)
	binary.LittleEndian.PutUint32(out[4:8], uint32(int32(w)))
	binary.LittleEndian.PutUint32(out[8:12], uint32(int32(h))) // 正高度 = 标准自底向上 DIB
	binary.LittleEndian.PutUint16(out[12:14], 1)               // bV5Planes = 1
	binary.LittleEndian.PutUint16(out[14:16], 32)              // bV5BitCount = 32
	binary.LittleEndian.PutUint32(out[16:20], biRGB)           // bV5Compression = BI_RGB
	binary.LittleEndian.PutUint32(out[20:24], uint32(imageSize))
	binary.LittleEndian.PutUint32(out[40:44], 0x00FF0000) // RedMask
	binary.LittleEndian.PutUint32(out[44:48], 0x0000FF00) // GreenMask
	binary.LittleEndian.PutUint32(out[48:52], 0x000000FF) // BlueMask
	binary.LittleEndian.PutUint32(out[52:56], 0xFF000000) // AlphaMask
	binary.LittleEndian.PutUint32(out[56:60], 0x73524742) // LCS_sRGB
	binary.LittleEndian.PutUint32(out[108:112], 4)        // LCS_GM_IMAGES

	nrgba, _ := img.(*image.NRGBA)
	rgba, _ := img.(*image.RGBA)

	for row := 0; row < h; row++ {
		srcY := b.Min.Y + (h - 1 - row)
		dstRow := out[headerSize+row*w*4 : headerSize+(row+1)*w*4]
		switch {
		case nrgba != nil:
			srcOff := (srcY-b.Min.Y)*nrgba.Stride + 0
			srcRow := nrgba.Pix[srcOff : srcOff+w*4]
			for x := 0; x < w; x++ {
				si := x * 4
				di := x * 4
				dstRow[di+0] = srcRow[si+2] // B
				dstRow[di+1] = srcRow[si+1] // G
				dstRow[di+2] = srcRow[si+0] // R
				dstRow[di+3] = srcRow[si+3] // A
			}
		case rgba != nil:
			srcOff := (srcY - b.Min.Y) * rgba.Stride
			srcRow := rgba.Pix[srcOff : srcOff+w*4]
			for x := 0; x < w; x++ {
				si := x * 4
				di := x * 4
				c := color.NRGBAModel.Convert(color.RGBA{
					R: srcRow[si+0], G: srcRow[si+1], B: srcRow[si+2], A: srcRow[si+3],
				}).(color.NRGBA)
				dstRow[di+0] = c.B
				dstRow[di+1] = c.G
				dstRow[di+2] = c.R
				dstRow[di+3] = c.A
			}
		default:
			for x := 0; x < w; x++ {
				c := color.NRGBAModel.Convert(img.At(b.Min.X+x, srcY)).(color.NRGBA)
				di := x * 4
				dstRow[di+0] = c.B
				dstRow[di+1] = c.G
				dstRow[di+2] = c.R
				dstRow[di+3] = c.A
			}
		}
	}
	return out, nil
}
