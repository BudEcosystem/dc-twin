package bluefield

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"math/rand"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"testing/iotest"
)

// component is one component image of a test package. A loc of 0 puts it after the one before; a
// size of 0 is its data's.
type component struct {
	version   string
	data      []byte
	loc, size int
}

// pldmPkg builds a DSP0267 package from header revision rev, its device records and components.
func pldmPkg(rev int, version string, records [][]byte, comps ...component) []byte {
	var b bytes.Buffer
	b.Write(pldmHeaderUUIDs[rev])
	b.Write([]byte{1, 0, 0})
	b.Write(make([]byte, 13)) // release date
	b.Write([]byte{8, 0, 1, byte(len(version))})
	b.WriteString(version)
	b.WriteByte(byte(len(records)))
	for _, rec := range records {
		_ = binary.Write(&b, binary.LittleEndian, uint16(2+len(rec)))
		b.Write(rec)
	}
	_ = binary.Write(&b, binary.LittleEndian, uint16(len(comps)))
	at := b.Len() + 4
	for _, c := range comps {
		at += 22 + len(c.version)
	}
	header := at
	for _, c := range comps {
		loc, size := c.loc, c.size
		if loc == 0 {
			loc = at
		}
		if size == 0 {
			size = len(c.data)
		}
		at += len(c.data)
		h := make([]byte, 22)
		binary.LittleEndian.PutUint32(h[12:], uint32(loc))
		binary.LittleEndian.PutUint32(h[16:], uint32(size))
		h[21] = byte(len(c.version))
		b.Write(h)
		b.WriteString(c.version)
	}
	b.Write([]byte{0, 0, 0, 0}) // header checksum
	for _, c := range comps {
		b.Write(c.data)
	}
	out := b.Bytes()
	binary.LittleEndian.PutUint16(out[17:], uint16(min(header, 1<<16-1)))
	return out
}

func fill(n int) []byte { return bytes.Repeat([]byte{0xA5}, n) }

func join(parts ...any) []byte {
	var out []byte
	for _, p := range parts {
		switch p := p.(type) {
		case string:
			out = append(out, p...)
		case []byte:
			out = append(out, p...)
		}
	}
	return out
}

type testPackage struct {
	name    string
	b       []byte
	version string // the BMC version expected of it; "-" for a package that is refused
}

func testPackages() []testPackage {
	rec := [][]byte{fill(12)}
	one := func(data []byte) []byte { return pldmPkg(0, "pkg-1", rec, component{version: "c1", data: data}) }
	head := len(one(nil))
	out := []testPackage{
		{"no version in the image", one(fill(500)), ""},
		{"version at the image's start", one(join("BF-24.10-17", fill(50))), "BF-24.10-17"},
		{"version at the image's end", one(join(fill(50), "BF-24.10-17")), "BF-24.10-17"},
		{"version near the end of a large image", one(join(fill(3*pldmWindow), "BF-24.10-17", fill(9))), "BF-24.10-17"},
		{"two versions", one(join(fill(9), "BF-24.10-17 BF-25.01-2")), "BF-24.10-17"},
		{"near misses", one(join("BF-BF-24.1-17 BF-2x.10-17 BF-24.10- BF-24.10-x BF-24.10-3")), "BF-24.10-3"},
		{"a number longer than a window", one(join("BF-24.10-", strings.Repeat("7", pldmWindow+pldmWindow/2), ".")), "BF-24.10-" + strings.Repeat("7", pldmWindow+pldmWindow/2)},
		{"no components", pldmPkg(0, "pkg-1", rec), ""},
		{"no records", pldmPkg(0, "pkg-1", nil, component{data: join("BF-24.10-17")}), "BF-24.10-17"},
		{"version after the image", join(one(fill(50)), "BF-24.10-17"), ""},
		{"the second image has it", pldmPkg(0, "p", rec, component{data: fill(50)}, component{data: join("BF-24.10-17")}), "BF-24.10-17"},
		{"the first image's wins though it comes later", pldmPkg(0, "p", rec, component{loc: 200, size: 60}, component{loc: 100, size: 60, data: join(fill(40), "BF-11.11-1", fill(70), "BF-22.22-2", fill(200))}), "BF-22.22-2"},
		{"images that overlap", pldmPkg(0, "p", rec, component{loc: 143, size: 100}, component{loc: 90, size: 200, data: join(fill(40), "BF-11.11-1", fill(20), "BF-22.22-2", fill(300))}), "BF-22.22-2"},
		{"an image cut inside the number", pldmPkg(0, "p", rec, component{size: 11, data: join("BF-24.10-1789", fill(20))}), "BF-24.10-17"},
		{"an image cut before the number", pldmPkg(0, "p", rec, component{size: 9, data: join("BF-24.10-1789", fill(20))}), ""},
		{"an image that is the header", pldmPkg(0, "BF-24.10-17", rec, component{loc: 1, size: 60, data: fill(20)}), "BF-24.10-17"},
		{"a header larger than a window", pldmPkg(0, "p", [][]byte{fill(60000), fill(60000), fill(60000)}, component{data: join(fill(20), "BF-24.10-17")}), "BF-24.10-17"},
		{"an image past the end", pldmPkg(0, "p", rec, component{size: 60, data: join("BF-24.10-17")}), "-"},
		{"an image past the end by one", pldmPkg(0, "p", rec, component{size: 12, data: join("BF-24.10-17")}), "-"},
		{"an empty image", pldmPkg(0, "p", rec, component{}), "-"},
		{"the second image past the end", pldmPkg(0, "p", rec, component{data: join("BF-24.10-17")}, component{loc: 1 << 31, size: 1<<32 - 1}), "-"},
		{"a record too short", pldmPkg(0, "p", [][]byte{fill(3)}), "-"},
		{"empty", nil, "-"},
		{"not a package", fill(3 * pldmWindow), "-"},
		{"a header size past the end", append(one(nil)[:17:17], append([]byte{0xFF, 0xFF}, one(nil)[19:]...)...), "-"},
	}
	for i := range pldmHeaderUUIDs {
		out = append(out, testPackage{fmt.Sprintf("header revision 1.%d", i), pldmPkg(i, "pkg-1", rec, component{version: "c1", data: join(fill(5), "BF-24.10-17", fill(5))}), "BF-24.10-17"})
	}
	// a version on each side of, and across, the end of the first window
	for d := -14; d <= 3; d++ {
		out = append(out, testPackage{fmt.Sprintf("version %+d from a window's end", d), one(join(fill(pldmWindow-head+d), "BF-24.10-17", fill(40))), "BF-24.10-17"})
	}
	return out
}

// readers are ways the same bytes can arrive.
var readers = map[string]func([]byte) io.Reader{
	"at once":        func(b []byte) io.Reader { return bytes.NewReader(b) },
	"by the byte":    func(b []byte) io.Reader { return iotest.OneByteReader(bytes.NewReader(b)) },
	"EOF with data":  func(b []byte) io.Reader { return iotest.DataErrReader(bytes.NewReader(b)) },
	"in odd lengths": func(b []byte) io.Reader { return &oddReader{b: b, r: rand.New(rand.NewSource(int64(len(b))))} },
}

type oddReader struct {
	b []byte
	r *rand.Rand
}

func (o *oddReader) Read(p []byte) (int, error) {
	if len(o.b) == 0 {
		return 0, io.EOF
	}
	n := copy(p[:min(len(p), o.r.Intn(20000))], o.b) // sometimes nothing, which a reader may do
	o.b = o.b[n:]
	return n, nil
}

// sameAsWhole compares what readImage makes of b, however it arrives, with the whole-buffer parser.
func sameAsWhole(t *testing.T, name string, b []byte) {
	t.Helper()
	want, wantErr := wholePLDM(b)
	for how, r := range readers {
		if how == "by the byte" && len(b) > 2000 {
			continue // slow; a large package's reads end inside its version in odd lengths too
		}
		got := readImage(r(b))
		if got.err != nil || got.size != int64(len(b)) {
			t.Fatalf("%s, %s: read %d of %d bytes: %v", name, how, got.size, len(b), got.err)
		}
		if fmt.Sprint(got.refused) != fmt.Sprint(wantErr) || !reflect.DeepEqual(got.pkg, want) {
			t.Fatalf("%s, %s: %.200v, %v; the whole-buffer parser says %.200v, %v", name, how, got.pkg, got.refused, want, wantErr)
		}
	}
}

// TestImageReadAsItArrives compares reading an image as it arrives with parsing it whole: for
// accepted and refused packages, each cut short at every byte, and each with bytes changed.
func TestImageReadAsItArrives(t *testing.T) {
	rnd := rand.New(rand.NewSource(1))
	for _, p := range testPackages() {
		got := readImage(bytes.NewReader(p.b))
		if p.version == "-" {
			if got.refused == nil {
				t.Errorf("%s: accepted as %.200v", p.name, got.pkg)
			}
		} else if got.refused != nil || got.pkg.bmcVersion != p.version {
			t.Errorf("%s: %.200v, %v; want version %.40s", p.name, got.pkg, got.refused, p.version)
		}
		sameAsWhole(t, p.name, p.b)
		cuts, changes := len(p.b), 50
		if len(p.b) > 2000 {
			cuts, changes = 3, 3
		}
		for i := 0; i < cuts; i++ {
			n := i
			if cuts != len(p.b) {
				n = rnd.Intn(len(p.b))
			}
			sameAsWhole(t, fmt.Sprintf("%s cut to %d bytes", p.name, n), p.b[:n])
		}
		for i := 0; i < changes && len(p.b) > 0; i++ {
			b := bytes.Clone(p.b)
			for k := 0; k <= rnd.Intn(3); k++ {
				b[rnd.Intn(min(len(b), 300))] = byte(rnd.Intn(256)) // where the header is
			}
			sameAsWhole(t, fmt.Sprintf("%s changed (%d)", p.name, i), b)
		}
	}
}

func FuzzImageReadAsItArrives(f *testing.F) {
	for _, p := range testPackages() {
		if len(p.b) < 2000 {
			f.Add(p.b)
		}
	}
	f.Fuzz(func(t *testing.T, b []byte) { sameAsWhole(t, "fuzz", b) })
}

// TestImageCutOff is a client that stops part way: its error is reported, whatever had arrived.
func TestImageCutOff(t *testing.T) {
	for _, p := range testPackages() {
		for _, n := range []int{0, 10, len(p.b) / 2, len(p.b)} {
			n = min(n, len(p.b))
			img := readImage(io.MultiReader(bytes.NewReader(p.b[:n]), iotest.ErrReader(io.ErrUnexpectedEOF)))
			if img.err != io.ErrUnexpectedEOF || img.size != int64(n) {
				t.Fatalf("%s cut off at %d: size %d, error %v", p.name, n, img.size, img.err)
			}
		}
	}
}

// zeros is n zero bytes, made as they are read.
func zeros(n int64) io.Reader { return io.LimitReader(zeroReader{}, n) }

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) { clear(p); return len(p), nil }

// TestImageIsNotHeld reads the largest image a BMC takes, its version at its very end, and one a
// byte larger. What is allocated must not be near the image's size (it is about 0.1 MB, and a few MB
// under the race detector): DPF updates many DPUs at once.
func TestImageIsNotHeld(t *testing.T) {
	version := "BF-24.10-17"
	head := pldmPkg(0, "p", nil, component{version: "c1", size: 1})
	size := int(maxImageBytes) - len(head)
	head = pldmPkg(0, "p", nil, component{version: "c1", size: size})
	for _, over := range []int64{0, 1} {
		r := io.MultiReader(bytes.NewReader(head), zeros(int64(size-len(version))), strings.NewReader(version), zeros(over))
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		img := readImage(r)
		runtime.ReadMemStats(&after)
		if img.err != nil || img.refused != nil || img.size != maxImageBytes+over || img.pkg.bmcVersion != version {
			t.Fatalf("%d over: %d bytes read, %v %v %v", over, img.size, img.pkg, img.refused, img.err)
		}
		if n := after.TotalAlloc - before.TotalAlloc; n > uint64(maxImageBytes)/20 {
			t.Errorf("%d over: %d KB allocated to read the image", over, n>>10)
		}
	}
}

// wholePLDM is the parser this package had before images were read as they arrive. It is kept here
// as what the streaming one must agree with.
func wholePLDM(b []byte) (*pldmPackage, error) {
	if len(b) < 36 {
		return nil, fmt.Errorf("too short for a PLDM firmware package")
	}
	known := false
	for _, u := range pldmHeaderUUIDs {
		if bytes.Equal(b[:16], u) {
			known = true
		}
	}
	if !known {
		return nil, fmt.Errorf("not a PLDM firmware update package (package header identifier %x)", b[:16])
	}
	o := 16
	o++ // PackageHeaderFormatRevision
	hsize := int(binary.LittleEndian.Uint16(b[o:]))
	o += 2
	o += 13 // PackageReleaseDateTime
	bitmapBits := int(binary.LittleEndian.Uint16(b[o:]))
	o += 2
	o++ // PackageVersionStringType
	vl := int(b[o])
	o++
	if o+vl > len(b) || hsize > len(b) {
		return nil, fmt.Errorf("PLDM package header overruns the package")
	}
	p := &pldmPackage{version: string(b[o : o+vl])}
	o += vl
	// FirmwareDeviceIdentificationArea: records of RecordLength bytes
	if o >= len(b) {
		return nil, fmt.Errorf("PLDM package header truncated")
	}
	records := int(b[o])
	o++
	for i := 0; i < records; i++ {
		if o+2 > len(b) {
			return nil, fmt.Errorf("PLDM device record %d truncated", i)
		}
		rl := int(binary.LittleEndian.Uint16(b[o:]))
		if rl < 11 || o+rl > len(b) {
			return nil, fmt.Errorf("PLDM device record %d has length %d", i, rl)
		}
		o += rl
	}
	// ComponentImageInformationArea
	if o+2 > len(b) {
		return nil, fmt.Errorf("PLDM component area truncated")
	}
	count := int(binary.LittleEndian.Uint16(b[o:]))
	o += 2
	var images [][2]int
	for i := 0; i < count; i++ {
		if o+22 > len(b) {
			return nil, fmt.Errorf("PLDM component %d truncated", i)
		}
		loc := int(binary.LittleEndian.Uint32(b[o+12:]))
		size := int(binary.LittleEndian.Uint32(b[o+16:]))
		cvl := int(b[o+21])
		o += 22
		if o+cvl > len(b) {
			return nil, fmt.Errorf("PLDM component %d version string truncated", i)
		}
		p.components = append(p.components, string(b[o:o+cvl]))
		o += cvl
		images = append(images, [2]int{loc, size})
	}
	_ = bitmapBits
	for _, im := range images {
		end := im[0] + im[1]
		if im[0] < 0 || end > len(b) || im[0] >= end {
			return nil, fmt.Errorf("PLDM component image at %d (%d bytes) lies outside the package (%d bytes)", im[0], im[1], len(b))
		}
		if v := bfBMCVersion.Find(b[im[0]:end]); v != nil && p.bmcVersion == "" {
			p.bmcVersion = string(v)
		}
	}
	return p, nil
}
