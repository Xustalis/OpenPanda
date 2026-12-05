// SPDX-License-Identifier: AGPL-3.0-or-later

package channel

import (
	"fmt"
	"strings"
)

// QRMatrix is an ISO/IEC 18004 QR Code matrix (Byte mode, Error Correction
// Level L, Versions 1..10 supporting up to 271 UTF-8 bytes) rendered locally
// without sending sensitive auth URLs to any third-party QR image server.
type QRMatrix struct {
	Size    int
	Modules [][]bool
}

type qrVersionSpec struct {
	version       int
	size          int
	totalCodeword int
	ecPerBlock    int
	blocks1       int
	data1         int
	blocks2       int
	data2         int
	align         []int
}

// ISO/IEC 18004 Table 9 — Error Correction Level L, Versions 1..10.
var qrVersionsL = []qrVersionSpec{
	{1, 21, 26, 7, 1, 19, 0, 0, nil},
	{2, 25, 44, 10, 1, 34, 0, 0, []int{6, 18}},
	{3, 29, 70, 15, 1, 55, 0, 0, []int{6, 22}},
	{4, 33, 100, 20, 1, 80, 0, 0, []int{6, 26}},
	{5, 37, 134, 26, 1, 108, 0, 0, []int{6, 30}},
	{6, 41, 172, 18, 2, 68, 0, 0, []int{6, 34}},
	{7, 45, 196, 20, 2, 78, 0, 0, []int{6, 22, 38}},
	{8, 49, 242, 24, 2, 97, 0, 0, []int{6, 24, 42}},
	{9, 53, 292, 30, 2, 116, 0, 0, []int{6, 26, 46}},
	{10, 57, 346, 18, 2, 68, 2, 69, []int{6, 28, 50}},
}

// EncodeQR encodes content into a scannable ISO/IEC 18004 QR Code matrix.
func EncodeQR(content string) (*QRMatrix, error) {
	data := []byte(content)
	var spec *qrVersionSpec
	for i := range qrVersionsL {
		v := &qrVersionsL[i]
		dataCap := v.blocks1*v.data1 + v.blocks2*v.data2
		countBits := 8
		if v.version >= 10 {
			countBits = 16
		}
		neededBits := 4 + countBits + len(data)*8
		if neededBits <= dataCap*8 {
			spec = v
			break
		}
	}
	if spec == nil {
		return nil, fmt.Errorf("qr: content length %d exceeds supported capacity (271 bytes)", len(data))
	}

	// 1. Build bit stream: Byte mode (0100) + char count + payload + terminator + pad bytes.
	dataCap := spec.blocks1*spec.data1 + spec.blocks2*spec.data2
	var bits []bool
	appendBits := func(val, n int) {
		for i := n - 1; i >= 0; i-- {
			bits = append(bits, ((val>>i)&1) == 1)
		}
	}
	appendBits(0x4, 4) // Byte mode
	if spec.version >= 10 {
		appendBits(len(data), 16)
	} else {
		appendBits(len(data), 8)
	}
	for _, b := range data {
		appendBits(int(b), 8)
	}
	// Terminator (up to 4 zero bits)
	for i := 0; i < 4 && len(bits) < dataCap*8; i++ {
		bits = append(bits, false)
	}
	// Pad to byte boundary
	for len(bits)%8 != 0 {
		bits = append(bits, false)
	}
	codewords := make([]byte, 0, dataCap)
	for i := 0; i < len(bits); i += 8 {
		var b byte
		for j := 0; j < 8; j++ {
			b <<= 1
			if bits[i+j] {
				b |= 1
			}
		}
		codewords = append(codewords, b)
	}
	padCycle := []byte{0xEC, 0x11}
	for i := 0; len(codewords) < dataCap; i++ {
		codewords = append(codewords, padCycle[i%2])
	}

	// 2. Split into RS blocks and interleave data + error correction codewords.
	gen := rsGeneratorPoly(spec.ecPerBlock)
	var dataBlocks [][]byte
	var ecBlocks [][]byte
	off := 0
	for i := 0; i < spec.blocks1; i++ {
		blk := codewords[off : off+spec.data1]
		off += spec.data1
		dataBlocks = append(dataBlocks, blk)
		ecBlocks = append(ecBlocks, rsRemainder(blk, gen))
	}
	for i := 0; i < spec.blocks2; i++ {
		blk := codewords[off : off+spec.data2]
		off += spec.data2
		dataBlocks = append(dataBlocks, blk)
		ecBlocks = append(ecBlocks, rsRemainder(blk, gen))
	}

	maxDataLen := spec.data1
	if spec.data2 > maxDataLen {
		maxDataLen = spec.data2
	}
	interleaved := make([]byte, 0, spec.totalCodeword)
	for i := 0; i < maxDataLen; i++ {
		for _, blk := range dataBlocks {
			if i < len(blk) {
				interleaved = append(interleaved, blk[i])
			}
		}
	}
	for i := 0; i < spec.ecPerBlock; i++ {
		for _, ec := range ecBlocks {
			interleaved = append(interleaved, ec[i])
		}
	}

	// 3. Place function patterns.
	n := spec.size
	modules := make([][]bool, n)
	isFunc := make([][]bool, n)
	for i := 0; i < n; i++ {
		modules[i] = make([]bool, n)
		isFunc[i] = make([]bool, n)
	}
	setFunc := func(r, c int, dark bool) {
		if r >= 0 && r < n && c >= 0 && c < n {
			modules[r][c] = dark
			isFunc[r][c] = true
		}
	}

	// Finder patterns + separators
	drawFinder := func(r0, c0 int) {
		for dr := -1; dr <= 7; dr++ {
			for dc := -1; dc <= 7; dc++ {
				r, c := r0+dr, c0+dc
				if r < 0 || r >= n || c < 0 || c >= n {
					continue
				}
				dark := false
				if dr >= 0 && dr <= 6 && dc >= 0 && dc <= 6 {
					if dr == 0 || dr == 6 || dc == 0 || dc == 6 || (dr >= 2 && dr <= 4 && dc >= 2 && dc <= 4) {
						dark = true
					}
				}
				setFunc(r, c, dark)
			}
		}
	}
	drawFinder(0, 0)
	drawFinder(0, n-7)
	drawFinder(n-7, 0)

	// Timing patterns
	for i := 8; i < n-8; i++ {
		setFunc(6, i, i%2 == 0)
		setFunc(i, 6, i%2 == 0)
	}

	// Alignment patterns (skip only the 3 corners occupied by finder patterns)
	for _, ar := range spec.align {
		for _, ac := range spec.align {
			if (ar == 6 && ac == 6) || (ar == 6 && ac == n-7) || (ar == n-7 && ac == 6) {
				continue
			}
			for dr := -2; dr <= 2; dr++ {
				for dc := -2; dc <= 2; dc++ {
					dark := dr == -2 || dr == 2 || dc == -2 || dc == 2 || (dr == 0 && dc == 0)
					setFunc(ar+dr, ac+dc, dark)
				}
			}
		}
	}

	// Reserve format info areas + dark module
	for i := 0; i <= 8; i++ {
		if i != 6 {
			setFunc(8, i, false)
			setFunc(i, 8, false)
		}
	}
	for i := 0; i < 8; i++ {
		setFunc(8, n-1-i, false)
	}
	for i := 0; i < 7; i++ {
		setFunc(n-1-i, 8, false)
	}
	setFunc(n-8, 8, true) // Dark module

	// Version info for versions >= 7 (18-bit BCH)
	if spec.version >= 7 {
		vBits := qrVersionInfoBits(spec.version)
		for i := 0; i < 18; i++ {
			dark := ((vBits >> i) & 1) == 1
			r := i / 3
			c := n - 11 + (i % 3)
			setFunc(r, c, dark)
			setFunc(c, r, dark)
		}
	}

	// 4. Zig-zag place interleaved bits into non-function modules.
	bitIdx := 0
	totalBits := len(interleaved) * 8
	up := true
	for col := n - 1; col >= 1; col -= 2 {
		if col == 6 {
			col-- // skip vertical timing column
		}
		for step := 0; step < n; step++ {
			r := step
			if up {
				r = n - 1 - step
			}
			for dx := 0; dx < 2; dx++ {
				c := col - dx
				if isFunc[r][c] {
					continue
				}
				dark := false
				if bitIdx < totalBits {
					dark = ((interleaved[bitIdx/8] >> (7 - (bitIdx % 8))) & 1) == 1
					bitIdx++
				}
				modules[r][c] = dark
			}
		}
		up = !up
	}

	// 5. Evaluate all 8 masks and choose lowest penalty score.
	bestMask := 0
	bestPenalty := 1 << 30
	var bestGrid [][]bool
	for mask := 0; mask < 8; mask++ {
		grid := make([][]bool, n)
		for r := 0; r < n; r++ {
			grid[r] = make([]bool, n)
			for c := 0; c < n; c++ {
				v := modules[r][c]
				if !isFunc[r][c] && qrMaskBit(mask, r, c) {
					v = !v
				}
				grid[r][c] = v
			}
		}
		applyFormatBits(grid, n, mask) // EC Level L = 01
		pen := qrPenalty(grid, n)
		if pen < bestPenalty {
			bestPenalty = pen
			bestMask = mask
			bestGrid = grid
		}
	}
	_ = bestMask
	return &QRMatrix{Size: n, Modules: bestGrid}, nil
}

// SVG renders the QR matrix as a crisp self-contained SVG image with standard
// 4-module quiet zone so every phone camera scans it reliably.
func (m *QRMatrix) SVG() string {
	const quiet = 4
	dim := m.Size + quiet*2
	var b strings.Builder
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %d %d" shape-rendering="crispEdges">`, dim, dim)
	fmt.Fprintf(&b, `<rect width="%d" height="%d" fill="#ffffff"/>`, dim, dim)
	b.WriteString(`<path fill="#000000" d="`)
	for r := 0; r < m.Size; r++ {
		for c := 0; c < m.Size; c++ {
			if m.Modules[r][c] {
				fmt.Fprintf(&b, "M%d,%dh1v1h-1z", c+quiet, r+quiet)
			}
		}
	}
	b.WriteString(`"/></svg>`)
	return b.String()
}

// TerminalArt renders a compact UTF-8 half-block QR code for CLI terminals.
func (m *QRMatrix) TerminalArt() string {
	const quiet = 2
	dim := m.Size + quiet*2
	at := func(r, c int) bool {
		rr, cc := r-quiet, c-quiet
		if rr < 0 || rr >= m.Size || cc < 0 || cc >= m.Size {
			return false
		}
		return m.Modules[rr][cc]
	}
	var b strings.Builder
	for r := 0; r < dim; r += 2 {
		for c := 0; c < dim; c++ {
			top := at(r, c)
			bot := r+1 < dim && at(r+1, c)
			// Invert for white quiet zone on dark terminals: dark module = space, light = block.
			switch {
			case !top && !bot:
				b.WriteRune('█')
			case !top && bot:
				b.WriteRune('▀')
			case top && !bot:
				b.WriteRune('▄')
			default:
				b.WriteRune(' ')
			}
		}
		b.WriteByte('\n')
	}
	return b.String()
}

func qrMaskBit(mask, r, c int) bool {
	switch mask {
	case 0:
		return (r+c)%2 == 0
	case 1:
		return r%2 == 0
	case 2:
		return c%3 == 0
	case 3:
		return (r+c)%3 == 0
	case 4:
		return (r/2+c/3)%2 == 0
	case 5:
		return (r*c)%2+(r*c)%3 == 0
	case 6:
		return ((r*c)%2+(r*c)%3)%2 == 0
	case 7:
		return ((r+c)%2+(r*c)%3)%2 == 0
	default:
		return false
	}
}

func applyFormatBits(grid [][]bool, n, mask int) {
	// EC Level L = 0b01; 5-bit data = (01 << 3) | mask.
	data := (0x01 << 3) | (mask & 0x7)
	rem := data
	for i := 0; i < 10; i++ {
		rem = (rem << 1) ^ (((rem >> 9) & 1) * 0x537)
	}
	bits := ((data << 10) | rem) ^ 0x5412

	// Top-left around finder
	coords1 := [15][2]int{
		{8, 0}, {8, 1}, {8, 2}, {8, 3}, {8, 4}, {8, 5}, {8, 7}, {8, 8},
		{7, 8}, {5, 8}, {4, 8}, {3, 8}, {2, 8}, {1, 8}, {0, 8},
	}
	for i := 0; i < 15; i++ {
		dark := ((bits >> (14 - i)) & 1) == 1
		grid[coords1[i][0]][coords1[i][1]] = dark
	}
	// Bottom-left (bit 14 MSB at bottom -> bit 8 up) + top-right (bit 7 -> bit 0 LSB right)
	for i := 0; i < 7; i++ {
		dark := ((bits >> (14 - i)) & 1) == 1
		grid[n-1-i][8] = dark
	}
	for i := 7; i < 15; i++ {
		dark := ((bits >> (14 - i)) & 1) == 1
		grid[8][n-15+i] = dark
	}
}

func qrVersionInfoBits(ver int) int {
	rem := ver
	for i := 0; i < 12; i++ {
		rem = (rem << 1) ^ (((rem >> 11) & 1) * 0x1F25)
	}
	return (ver << 12) | rem
}

func qrPenalty(g [][]bool, n int) int {
	score := 0
	// Rule 1: adjacent runs of 5+ same color
	for r := 0; r < n; r++ {
		run := 1
		for c := 1; c < n; c++ {
			if g[r][c] == g[r][c-1] {
				run++
			} else {
				if run >= 5 {
					score += 3 + (run - 5)
				}
				run = 1
			}
		}
		if run >= 5 {
			score += 3 + (run - 5)
		}
	}
	for c := 0; c < n; c++ {
		run := 1
		for r := 1; r < n; r++ {
			if g[r][c] == g[r-1][c] {
				run++
			} else {
				if run >= 5 {
					score += 3 + (run - 5)
				}
				run = 1
			}
		}
		if run >= 5 {
			score += 3 + (run - 5)
		}
	}
	// Rule 2: 2x2 blocks
	for r := 0; r < n-1; r++ {
		for c := 0; c < n-1; c++ {
			v := g[r][c]
			if g[r][c+1] == v && g[r+1][c] == v && g[r+1][c+1] == v {
				score += 3
			}
		}
	}
	return score
}

// GF(256) arithmetic with primitive polynomial x^8 + x^4 + x^3 + x^2 + 1 (0x11D).
func gfMul(a, b byte) byte {
	var res byte
	for i := 0; i < 8; i++ {
		if (b & 1) != 0 {
			res ^= a
		}
		hi := (a & 0x80) != 0
		a <<= 1
		if hi {
			a ^= 0x1D
		}
		b >>= 1
	}
	return res
}

func rsGeneratorPoly(degree int) []byte {
	poly := []byte{1}
	root := byte(1)
	for i := 0; i < degree; i++ {
		next := make([]byte, len(poly)+1)
		for j, coef := range poly {
			next[j] ^= coef
			next[j+1] ^= gfMul(coef, root)
		}
		poly = next
		root = gfMul(root, 2)
	}
	return poly
}

func rsRemainder(data, gen []byte) []byte {
	deg := len(gen) - 1
	rem := make([]byte, deg)
	for _, b := range data {
		factor := b ^ rem[0]
		copy(rem, rem[1:])
		rem[deg-1] = 0
		for i := 0; i < deg; i++ {
			rem[i] ^= gfMul(gen[i+1], factor)
		}
	}
	return rem
}
