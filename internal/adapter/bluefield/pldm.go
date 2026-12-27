package bluefield

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"regexp"
	"slices"
)

// A BlueField BMC takes its own firmware as a PLDM firmware update package (DMTF DSP0267): a
// header naming the package, the devices it applies to and its component images, then the
// images. NVIDIA's BF3 BMC package (bf3-bmc-<ver>_opn.fwpkg, the one DPF pushes when a BMC is
// older than it supports) names its package and components after the CEC ("cec1736ApFwPkg-
// 02410017"); the version the BMC reports once it runs the new image (BMC_Firmware's Version,
// "BF-24.10-17") is the one the BMC image carries, so that is what the twin reads.

// pldmHeaderUUIDs are the package header identifiers of DSP0267 1.0 and 1.1 (and later
// revisions that keep the 1.1 layout for what is read here).
var pldmHeaderUUIDs = [][]byte{
	{0xF0, 0x18, 0x87, 0x8C, 0xCB, 0x7D, 0x49, 0x43, 0x98, 0x00, 0xA0, 0x2F, 0x05, 0x9A, 0xCA, 0x02}, // 1.0
	{0x12, 0x44, 0xD2, 0x64, 0x8D, 0x7D, 0x47, 0x18, 0xA0, 0x30, 0xFC, 0x8A, 0x56, 0x58, 0x7D, 0x5A}, // 1.1
	{0x31, 0x19, 0xCE, 0x2F, 0xE8, 0x0A, 0x4A, 0x99, 0xAF, 0x6D, 0x46, 0xF8, 0xB1, 0x21, 0xF6, 0xBF}, // 1.2
	{0x7B, 0x29, 0x1C, 0x99, 0x6D, 0xB6, 0x42, 0x08, 0x80, 0x1B, 0x02, 0x02, 0x6E, 0x46, 0x3C, 0x78}, // 1.3
}

// pldmPackage is what the twin reads of a package.
type pldmPackage struct {
	version    string   // PackageVersionString
	components []string // ComponentVersionString of each component image
	bmcVersion string   // the BlueField BMC version its image carries ("BF-24.10-17"), if any
}

var bfBMCVersion = regexp.MustCompile(`BF-\d{2}\.\d{2}-\d+`)

// pushedImage is an image as it arrives: how much of it has, and the error that cut it off.
type pushedImage struct {
	r    io.Reader
	size int64
	err  error
}

func (im *pushedImage) Read(p []byte) (int, error) {
	if im.err != nil {
		return 0, im.err
	}
	n, err := im.r.Read(p)
	im.size += int64(n)
	if err != nil && err != io.EOF {
		im.err = err
	}
	return n, err
}

// pldmWindow is how much of a package is read at a time, and all that is held of one whose
// header fits in it. An image is up to 200 MB, and many DPUs' BMCs are updated at once.
const pldmWindow = 64 << 10

// parsePLDM reads a DSP0267 package header and the version its BMC image carries, holding the
// header and a window of the images, not the package. It reads an accepted package to its end; one
// it refuses may be left part read.
func parsePLDM(im *pushedImage) (*pldmPackage, error) {
	b := make([]byte, 0, pldmWindow)
	// has reads on until b holds the package's first n bytes; false if the package is shorter
	has := func(n int) bool {
		for len(b) < n {
			if len(b) == cap(b) {
				b = slices.Grow(b, pldmWindow)
			}
			k, err := im.Read(b[len(b):cap(b)])
			b = b[:len(b)+k]
			if err != nil {
				return len(b) >= n
			}
		}
		return true
	}
	if !has(36) {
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
	if !has(o+vl) || !has(hsize) {
		return nil, fmt.Errorf("PLDM package header overruns the package")
	}
	p := &pldmPackage{version: string(b[o : o+vl])}
	o += vl
	// FirmwareDeviceIdentificationArea: records of RecordLength bytes
	if !has(o + 1) {
		return nil, fmt.Errorf("PLDM package header truncated")
	}
	records := int(b[o])
	o++
	for i := 0; i < records; i++ {
		if !has(o + 2) {
			return nil, fmt.Errorf("PLDM device record %d truncated", i)
		}
		rl := int(binary.LittleEndian.Uint16(b[o:]))
		if rl < 11 || !has(o+rl) {
			return nil, fmt.Errorf("PLDM device record %d has length %d", i, rl)
		}
		o += rl
	}
	// ComponentImageInformationArea
	if !has(o + 2) {
		return nil, fmt.Errorf("PLDM component area truncated")
	}
	count := int(binary.LittleEndian.Uint16(b[o:]))
	o += 2
	var images [][2]int
	for i := 0; i < count; i++ {
		if !has(o + 22) {
			return nil, fmt.Errorf("PLDM component %d truncated", i)
		}
		loc := int(binary.LittleEndian.Uint32(b[o+12:]))
		size := int(binary.LittleEndian.Uint32(b[o+16:]))
		cvl := int(b[o+21])
		o += 22
		if !has(o + cvl) {
			return nil, fmt.Errorf("PLDM component %d version string truncated", i)
		}
		p.components = append(p.components, string(b[o:o+cvl]))
		o += cvl
		images = append(images, [2]int{loc, size})
	}
	_ = bitmapBits
	p.findBMCVersion(b, im, images)
	// where the images end is checked once the package's size is known
	if _, err := io.Copy(io.Discard, im); err != nil {
		return nil, err
	}
	for _, image := range images {
		end := image[0] + image[1]
		if image[0] < 0 || int64(end) > im.size || image[0] >= end {
			return nil, fmt.Errorf("PLDM component image at %d (%d bytes) lies outside the package (%d bytes)", image[0], image[1], im.size)
		}
	}
	return p, nil
}

// findBMCVersion sets bmcVersion to the first version in the first of images that carries one. b is
// what has been read of the package and r is the rest, which it reads only as far as it needs. The
// images may overlap and come in any order, so each version found is tried against all of them.
func (p *pldmPackage) findBMCVersion(b []byte, r io.Reader, images [][2]int) {
	const shortest = len("BF-24.10-1")
	at := 0 // b's offset in the package
	for ended := false; ; {
		done := 0 // how much of b is finished with
		for len(images) > 0 {
			m := bfBMCVersion.FindIndex(b[done:])
			if m == nil {
				done = max(done, len(b)-(shortest-1)) // a version may have begun in what is kept
				break
			}
			start, end := done+m[0], done+m[1]
			if end == len(b) && !ended {
				done = start // its last number may go on
				break
			}
			for i, image := range images {
				lo, hi := image[0]-at, image[0]+image[1]-at
				if start >= lo && start+shortest <= hi {
					p.bmcVersion = string(b[start:min(end, hi)])
					images = images[:i] // only an earlier image's would replace it
					break
				}
			}
			done = end
		}
		if ended || len(images) == 0 {
			return
		}
		at += done
		b = b[:copy(b, b[done:])]
		if len(b) > cap(b)/2 {
			b = slices.Grow(b, cap(b))
		}
		n, err := io.ReadFull(r, b[len(b):cap(b)]) // full, so that a long number is not gone over at each read
		b = b[:len(b)+n]
		ended = err != nil
	}
}
