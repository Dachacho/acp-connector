package mobile

import (
	"fmt"
	"strconv"
	"strings"
)

const (
	qrMaxVersion = 10
	qrQuietZone  = 4
	qrMaxBytes   = 213 // Version 10-M Byte mode capacity
)

// qrTableEntry describes the RS block structure and alignment centers for a
// QR version at Error Correction Level M.
type qrTableEntry struct {
	totalCodewords int
	ecPerBlock     int
	group1Blocks   int
	group1Data     int
	group2Blocks   int
	group2Data     int
	alignment      []int
}

// qrVersions is indexed by QR version (1..10) for Error Correction Level M.
var qrVersions = [qrMaxVersion + 1]qrTableEntry{
	{},
	{
		totalCodewords: 26,
		ecPerBlock:     10,
		group1Blocks:   1,
		group1Data:     16,
	},
	{
		totalCodewords: 44,
		ecPerBlock:     16,
		group1Blocks:   1,
		group1Data:     28,
		alignment:      []int{6, 18},
	},
	{
		totalCodewords: 70,
		ecPerBlock:     26,
		group1Blocks:   1,
		group1Data:     44,
		alignment:      []int{6, 22},
	},
	{
		totalCodewords: 100,
		ecPerBlock:     18,
		group1Blocks:   2,
		group1Data:     32,
		alignment:      []int{6, 26},
	},
	{
		totalCodewords: 134,
		ecPerBlock:     24,
		group1Blocks:   2,
		group1Data:     43,
		alignment:      []int{6, 30},
	},
	{
		totalCodewords: 172,
		ecPerBlock:     16,
		group1Blocks:   4,
		group1Data:     27,
		alignment:      []int{6, 34},
	},
	{
		totalCodewords: 196,
		ecPerBlock:     18,
		group1Blocks:   4,
		group1Data:     31,
		alignment:      []int{6, 22, 38},
	},
	{
		totalCodewords: 242,
		ecPerBlock:     22,
		group1Blocks:   2,
		group1Data:     38,
		group2Blocks:   2,
		group2Data:     39,
		alignment:      []int{6, 24, 42},
	},
	{
		totalCodewords: 292,
		ecPerBlock:     22,
		group1Blocks:   3,
		group1Data:     36,
		group2Blocks:   2,
		group2Data:     37,
		alignment:      []int{6, 26, 46},
	},
	{
		totalCodewords: 346,
		ecPerBlock:     26,
		group1Blocks:   4,
		group1Data:     43,
		group2Blocks:   1,
		group2Data:     44,
		alignment:      []int{6, 28, 50},
	},
}

// GF(256) arithmetic for QR Reed-Solomon, primitive polynomial 0x11D.
var (
	qrGFExp [512]byte
	qrGFLog [256]byte
)

func init() {
	x := 1
	for i := 0; i < 255; i++ {
		qrGFExp[i] = byte(x)
		qrGFLog[x] = byte(i)
		x <<= 1
		if x&0x100 != 0 {
			x ^= 0x11D
		}
	}
	for i := 255; i < len(qrGFExp); i++ {
		qrGFExp[i] = qrGFExp[i-255]
	}
}

func qrGFMul(a, b byte) byte {
	if a == 0 || b == 0 {
		return 0
	}
	return qrGFExp[int(qrGFLog[a])+int(qrGFLog[b])]
}

// qrRSGenerator returns the RS generator polynomial of the given degree,
// with coefficients in descending power order and a leading coefficient of 1.
func qrRSGenerator(degree int) []byte {
	gen := []byte{1}
	for i := 0; i < degree; i++ {
		root := qrGFExp[i]
		next := make([]byte, len(gen)+1)
		for j, coeff := range gen {
			next[j] ^= coeff
			next[j+1] ^= qrGFMul(coeff, root)
		}
		gen = next
	}
	return gen
}

// qrRSRemainder computes the Reed-Solomon error correction codewords for data
// using the supplied generator polynomial.
func qrRSRemainder(data, gen []byte) []byte {
	degree := len(gen) - 1
	rem := make([]byte, degree)
	for _, b := range data {
		factor := b ^ rem[0]
		for j := 0; j < degree-1; j++ {
			rem[j] = rem[j+1] ^ qrGFMul(gen[j+1], factor)
		}
		rem[degree-1] = qrGFMul(gen[degree], factor)
	}
	return rem
}

func qrDataCodewordCount(info qrTableEntry) int {
	return info.group1Blocks*info.group1Data + info.group2Blocks*info.group2Data
}

func qrByteCapacity(version int) int {
	info := qrVersions[version]
	countBits := 8
	if version >= 10 {
		countBits = 16
	}
	return (qrDataCodewordCount(info)*8 - 4 - countBits) / 8
}

type qrBitBuffer struct {
	bits []bool
}

func (b *qrBitBuffer) append(value uint32, length int) {
	for i := length - 1; i >= 0; i-- {
		b.bits = append(b.bits, (value>>uint(i))&1 != 0)
	}
}

func qrChooseVersion(byteLen int) (int, bool) {
	for version := 1; version <= qrMaxVersion; version++ {
		if byteLen <= qrByteCapacity(version) {
			return version, true
		}
	}
	return 0, false
}

type qrBlock struct {
	data []byte
	ec   []byte
}

func qrBuildCodewords(content []byte, version int) []byte {
	info := qrVersions[version]
	dataCW := qrDataCodewordCount(info)
	capacityBits := dataCW * 8

	var buf qrBitBuffer
	buf.append(0b0100, 4) // Byte mode.
	countBits := 8
	if version >= 10 {
		countBits = 16
	}
	buf.append(uint32(len(content)), countBits)
	for _, b := range content {
		buf.append(uint32(b), 8)
	}

	// Terminator (up to 4 zero bits).
	for i := 0; i < 4 && len(buf.bits) < capacityBits; i++ {
		buf.bits = append(buf.bits, false)
	}
	// Pad to a codeword boundary.
	for len(buf.bits)%8 != 0 && len(buf.bits) < capacityBits {
		buf.bits = append(buf.bits, false)
	}

	data := make([]byte, dataCW)
	for i := 0; i < len(buf.bits); i++ {
		if buf.bits[i] {
			data[i/8] |= 1 << uint(7-i%8)
		}
	}
	// Pad codewords, alternating 0xEC and 0x11.
	pad := [2]byte{0xEC, 0x11}
	for i, padIdx := len(buf.bits)/8, 0; i < dataCW; i, padIdx = i+1, padIdx+1 {
		data[i] = pad[padIdx%2]
	}

	blocks := make([]qrBlock, 0, info.group1Blocks+info.group2Blocks)
	offset := 0
	for i := 0; i < info.group1Blocks; i++ {
		block := qrBlock{data: append([]byte(nil), data[offset:offset+info.group1Data]...)}
		offset += info.group1Data
		blocks = append(blocks, block)
	}
	for i := 0; i < info.group2Blocks; i++ {
		block := qrBlock{data: append([]byte(nil), data[offset:offset+info.group2Data]...)}
		offset += info.group2Data
		blocks = append(blocks, block)
	}

	gen := qrRSGenerator(info.ecPerBlock)
	for i := range blocks {
		blocks[i].ec = qrRSRemainder(blocks[i].data, gen)
	}

	result := make([]byte, 0, info.totalCodewords)
	maxData := info.group1Data
	if info.group2Data > maxData {
		maxData = info.group2Data
	}
	for i := 0; i < maxData; i++ {
		for _, block := range blocks {
			if i < len(block.data) {
				result = append(result, block.data[i])
			}
		}
	}
	for i := 0; i < info.ecPerBlock; i++ {
		for _, block := range blocks {
			result = append(result, block.ec[i])
		}
	}
	return result
}

func qrFormatBits(mask int) int {
	// Error Correction Level M is encoded as 00 in the top two format bits.
	data := mask
	rem := data
	for i := 0; i < 10; i++ {
		rem = (rem << 1) ^ ((rem >> 9) * 0x537)
	}
	return ((data << 10) | rem) ^ 0x5412
}

func qrVersionBits(version int) int {
	rem := version
	for i := 0; i < 12; i++ {
		rem = (rem << 1) ^ ((rem >> 11) * 0x1F25)
	}
	return (version << 12) | rem
}

func qrMaskBit(mask, row, col int) bool {
	switch mask {
	case 0:
		return (row+col)%2 == 0
	case 1:
		return row%2 == 0
	case 2:
		return col%3 == 0
	case 3:
		return (row+col)%3 == 0
	case 4:
		return (row/2+col/3)%2 == 0
	case 5:
		return (row*col)%2+(row*col)%3 == 0
	case 6:
		return ((row*col)%2+(row*col)%3)%2 == 0
	case 7:
		return ((row+col)%2+(row*col)%3)%2 == 0
	}
	return false
}

func qrNewMatrix(size int) [][]bool {
	matrix := make([][]bool, size)
	for i := range matrix {
		matrix[i] = make([]bool, size)
	}
	return matrix
}

func qrCloneMatrix(matrix [][]bool) [][]bool {
	out := make([][]bool, len(matrix))
	for i := range matrix {
		out[i] = append([]bool(nil), matrix[i]...)
	}
	return out
}

func qrDrawFormatBits(modules [][]bool, size, mask int) {
	bits := qrFormatBits(mask)
	bit := func(i int) bool { return (bits>>uint(i))&1 != 0 }

	for i := 0; i <= 5; i++ {
		modules[i][8] = bit(i)
	}
	modules[7][8] = bit(6)
	modules[8][8] = bit(7)
	modules[8][7] = bit(8)
	for i := 9; i < 15; i++ {
		modules[8][14-i] = bit(i)
	}

	for i := 0; i < 8; i++ {
		modules[8][size-1-i] = bit(i)
	}
	for i := 8; i < 15; i++ {
		modules[size-15+i][8] = bit(i)
	}
	modules[size-8][8] = true
}

func qrDrawVersionBits(modules [][]bool, size, version int) {
	bits := qrVersionBits(version)
	for i := 0; i < 18; i++ {
		bit := (bits>>uint(i))&1 != 0
		a := size - 11 + i%3
		b := i / 3
		modules[b][a] = bit
		modules[a][b] = bit
	}
}

func qrPenalty(modules [][]bool) int {
	size := len(modules)
	penalty := 0

	// Rule 1: runs of 5+ same-colored modules in rows and columns.
	for r := 0; r < size; r++ {
		runColor := false
		runLen := 0
		for c := 0; c < size; c++ {
			if c == 0 || modules[r][c] != runColor {
				runColor = modules[r][c]
				runLen = 1
			} else {
				runLen++
			}
			if runLen == 5 {
				penalty += 3
			} else if runLen > 5 {
				penalty++
			}
		}
	}
	for c := 0; c < size; c++ {
		runColor := false
		runLen := 0
		for r := 0; r < size; r++ {
			if r == 0 || modules[r][c] != runColor {
				runColor = modules[r][c]
				runLen = 1
			} else {
				runLen++
			}
			if runLen == 5 {
				penalty += 3
			} else if runLen > 5 {
				penalty++
			}
		}
	}

	// Rule 2: 2x2 blocks of same-colored modules.
	for r := 0; r < size-1; r++ {
		for c := 0; c < size-1; c++ {
			v := modules[r][c]
			if modules[r][c+1] == v && modules[r+1][c] == v && modules[r+1][c+1] == v {
				penalty += 3
			}
		}
	}

	// Rule 3: finder-like 1:1:3:1:1 patterns with 4 light modules on a side.
	const (
		patternAfter  = 0b10111010000 // 1011101 followed by 0000
		patternBefore = 0b00001011101 // 0000 followed by 1011101
	)
	for r := 0; r < size; r++ {
		window := 0
		for c := 0; c < size; c++ {
			window = (window << 1) & 0x7FF
			if modules[r][c] {
				window |= 1
			}
			if c >= 10 && (window == patternAfter || window == patternBefore) {
				penalty += 40
			}
		}
	}
	for c := 0; c < size; c++ {
		window := 0
		for r := 0; r < size; r++ {
			window = (window << 1) & 0x7FF
			if modules[r][c] {
				window |= 1
			}
			if r >= 10 && (window == patternAfter || window == patternBefore) {
				penalty += 40
			}
		}
	}

	// Rule 4: deviation of dark-module proportion from 50%.
	dark := 0
	for r := 0; r < size; r++ {
		for c := 0; c < size; c++ {
			if modules[r][c] {
				dark++
			}
		}
	}
	total := size * size
	diff := qrAbs(dark*20 - total*10)
	penalty += (diff / total) * 10

	return penalty
}

func qrAbs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

func qrBuildMatrix(codewords []byte, version int) [][]bool {
	info := qrVersions[version]
	size := 17 + 4*version
	modules := qrNewMatrix(size)
	isFunction := qrNewMatrix(size)

	setFunc := func(row, col int, dark bool) {
		modules[row][col] = dark
		isFunction[row][col] = true
	}

	// Finder patterns and their separators.
	finderOrigins := [][2]int{{0, 0}, {0, size - 7}, {size - 7, 0}}
	for _, origin := range finderOrigins {
		top, left := origin[0], origin[1]
		for dr := -1; dr <= 7; dr++ {
			for dc := -1; dc <= 7; dc++ {
				row, col := top+dr, left+dc
				if row < 0 || row >= size || col < 0 || col >= size {
					continue
				}
				dark := false
				if dr >= 0 && dr < 7 && dc >= 0 && dc < 7 {
					dark = dr == 0 || dr == 6 || dc == 0 || dc == 6 ||
						(dr >= 2 && dr <= 4 && dc >= 2 && dc <= 4)
				}
				setFunc(row, col, dark)
			}
		}
	}

	// Timing patterns between the separators.
	for i := 8; i < size-8; i++ {
		setFunc(6, i, i%2 == 0)
		setFunc(i, 6, i%2 == 0)
	}

	// Alignment patterns, skipping the three finder corners.
	centers := info.alignment
	for i, centerRow := range centers {
		for j, centerCol := range centers {
			if (i == 0 && j == 0) ||
				(i == 0 && j == len(centers)-1) ||
				(i == len(centers)-1 && j == 0) {
				continue
			}
			for dr := -2; dr <= 2; dr++ {
				for dc := -2; dc <= 2; dc++ {
					dark := qrAbs(dr) == 2 || qrAbs(dc) == 2 || (dr == 0 && dc == 0)
					setFunc(centerRow+dr, centerCol+dc, dark)
				}
			}
		}
	}

	// Dark module.
	setFunc(size-8, 8, true)

	// Reserve format information areas.
	for i := 0; i <= 5; i++ {
		setFunc(i, 8, false)
	}
	setFunc(7, 8, false)
	setFunc(8, 8, false)
	setFunc(8, 7, false)
	for i := 9; i < 15; i++ {
		setFunc(8, 14-i, false)
	}
	for i := 0; i < 8; i++ {
		setFunc(8, size-1-i, false)
	}
	for i := 8; i < 15; i++ {
		setFunc(size-15+i, 8, false)
	}

	// Reserve and draw version information for versions 7..10.
	if version >= 7 {
		for i := 0; i < 18; i++ {
			a := size - 11 + i%3
			b := i / 3
			setFunc(b, a, false)
			setFunc(a, b, false)
		}
		qrDrawVersionBits(modules, size, version)
	}

	// Place data and error correction bits in the zigzag pattern.
	bitIdx := 0
	totalBits := len(codewords) * 8
	for right := size - 1; right >= 1; right -= 2 {
		if right == 6 {
			right = 5
		}
		upward := ((right + 1) & 2) == 0
		for vert := 0; vert < size; vert++ {
			row := vert
			if upward {
				row = size - 1 - vert
			}
			for j := 0; j < 2; j++ {
				col := right - j
				if isFunction[row][col] {
					continue
				}
				if bitIdx < totalBits {
					bit := (codewords[bitIdx/8] >> uint(7-bitIdx%8)) & 1
					modules[row][col] = bit == 1
				}
				bitIdx++
			}
		}
	}

	// Apply each of the 8 masks, draw format bits, and keep the lowest penalty.
	bestPenalty := int(^uint(0) >> 1)
	var best [][]bool
	for mask := 0; mask < 8; mask++ {
		candidate := qrCloneMatrix(modules)
		for row := 0; row < size; row++ {
			for col := 0; col < size; col++ {
				if !isFunction[row][col] && qrMaskBit(mask, row, col) {
					candidate[row][col] = !candidate[row][col]
				}
			}
		}
		qrDrawFormatBits(candidate, size, mask)
		penalty := qrPenalty(candidate)
		if penalty < bestPenalty {
			bestPenalty = penalty
			best = candidate
		}
	}
	return best
}

// EncodeQRMatrix encodes content as a QR code using Byte mode and Error
// Correction Level M, returning an NxN matrix where true means a dark module.
func EncodeQRMatrix(content string) ([][]bool, error) {
	if content == "" {
		return nil, fmt.Errorf("qr: content must not be empty")
	}
	if len(content) > qrMaxBytes {
		return nil, fmt.Errorf("qr: content exceeds Version 10-M byte capacity (%d bytes)", qrMaxBytes)
	}
	version, ok := qrChooseVersion(len(content))
	if !ok {
		return nil, fmt.Errorf("qr: content exceeds Version 10-M byte capacity (%d bytes)", qrMaxBytes)
	}
	codewords := qrBuildCodewords([]byte(content), version)
	return qrBuildMatrix(codewords, version), nil
}

// EncodeQRSVG encodes content as a QR code and renders it as a compact,
// self-contained SVG string with a 4-module quiet zone.
func EncodeQRSVG(content string) (string, error) {
	matrix, err := EncodeQRMatrix(content)
	if err != nil {
		return "", err
	}
	size := len(matrix)
	width := size + 2*qrQuietZone

	var b strings.Builder
	b.WriteString(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 `)
	b.WriteString(strconv.Itoa(width))
	b.WriteByte(' ')
	b.WriteString(strconv.Itoa(width))
	b.WriteString(`" shape-rendering="crispEdges" role="img" aria-label="Pairing QR code"><rect width="`)
	b.WriteString(strconv.Itoa(width))
	b.WriteString(`" height="`)
	b.WriteString(strconv.Itoa(width))
	b.WriteString(`" fill="#ffffff"/><path fill="#111113" d="`)

	for row := 0; row < size; row++ {
		for col := 0; col < size; col++ {
			if !matrix[row][col] {
				continue
			}
			b.WriteByte('M')
			b.WriteString(strconv.Itoa(col + qrQuietZone))
			b.WriteByte(',')
			b.WriteString(strconv.Itoa(row + qrQuietZone))
			b.WriteString("h1v1h-1z")
		}
	}

	b.WriteString(`"/></svg>`)
	return b.String(), nil
}
