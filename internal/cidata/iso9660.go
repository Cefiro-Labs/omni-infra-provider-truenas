package cidata

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"sort"
	"strings"
)

// The image is built in memory because the provider container has a read-only
// root filesystem, and the volume only ever holds two short text files in the
// root directory. Layout, in 2048-byte sectors:
//
//	 0-15  system area (unused)
//	16     primary volume descriptor
//	17     volume descriptor set terminator
//	18     path table, little endian
//	19     path table, big endian
//	20     root directory
//	21-    file contents
const (
	sectorSize = 2048

	sectorPVD        = 16
	sectorTerminator = 17
	sectorPathTableL = 18
	sectorPathTableM = 19
	sectorRoot       = 20
	sectorFiles      = 21

	pathTableSize = 10
	dirRecordBase = 33
	flagDirectory = 2
)

type isoFile struct {
	name string
	data []byte
}

// buildISO returns an ISO 9660 image with the given files in its root directory.
//
// Names are stored as "META-DATA.;1". Without Rock Ridge or Joliet extensions
// Linux shows that as "meta-data": it lower-cases names and drops the version
// suffix, which is why no extensions are needed here.
func buildISO(label string, files []isoFile) ([]byte, error) {
	if len(label) == 0 || len(label) > 32 {
		return nil, fmt.Errorf("iso9660: volume label %q must have 1 to 32 characters", label)
	}

	files = append([]isoFile(nil), files...)
	sort.Slice(files, func(i, j int) bool { return files[i].name < files[j].name })

	var root, contents bytes.Buffer

	root.Write(dirRecord("\x00", sectorRoot, sectorSize, true))
	root.Write(dirRecord("\x01", sectorRoot, sectorSize, true))

	for _, f := range files {
		if f.name == "" || len(f.name) > 28 || strings.ContainsAny(f.name, "/;.") {
			return nil, fmt.Errorf("iso9660: unsupported file name %q", f.name)
		}

		sector := uint32(sectorFiles + contents.Len()/sectorSize)
		root.Write(dirRecord(strings.ToUpper(f.name)+".;1", sector, uint32(len(f.data)), false))
		contents.Write(f.data)
		padToSector(&contents)
	}

	if root.Len() > sectorSize {
		return nil, fmt.Errorf("iso9660: too many files (%d)", len(files))
	}

	totalSectors := uint32(sectorFiles + contents.Len()/sectorSize)

	image := make([]byte, sectorFiles*sectorSize, int(totalSectors)*sectorSize)
	copy(image[sectorPVD*sectorSize:], primaryVolumeDescriptor(label, totalSectors))
	copy(image[sectorTerminator*sectorSize:], append([]byte{255}, "CD001\x01"...))
	copy(image[sectorPathTableL*sectorSize:], pathTable(binary.LittleEndian))
	copy(image[sectorPathTableM*sectorSize:], pathTable(binary.BigEndian))
	copy(image[sectorRoot*sectorSize:], root.Bytes())

	return append(image, contents.Bytes()...), nil
}

func primaryVolumeDescriptor(label string, totalSectors uint32) []byte {
	d := make([]byte, sectorSize)

	d[0] = 1
	copy(d[1:], "CD001\x01")
	fillSpaces(d[8:72], "")           // system identifier, volume identifier
	fillSpaces(d[40:72], label)       // volume identifier
	putBoth32(d[80:], totalSectors)   // volume space size
	putBoth16(d[120:], 1)             // volume set size
	putBoth16(d[124:], 1)             // volume sequence number
	putBoth16(d[128:], sectorSize)    // logical block size
	putBoth32(d[132:], pathTableSize) // path table size
	binary.LittleEndian.PutUint32(d[140:], sectorPathTableL)
	binary.BigEndian.PutUint32(d[148:], sectorPathTableM)
	copy(d[156:190], dirRecord("\x00", sectorRoot, sectorSize, true))
	fillSpaces(d[190:813], "") // volume set, publisher, preparer, application and file identifiers

	// Creation, modification, expiration and effective dates: "not specified",
	// so the same settings always produce the same image.
	for offset := 813; offset < 881; offset += 17 {
		copy(d[offset:], "0000000000000000\x00")
	}

	d[881] = 1 // file structure version

	return d
}

// pathTable has one entry, the root directory.
func pathTable(order binary.ByteOrder) []byte {
	t := make([]byte, pathTableSize)
	t[0] = 1 // length of the identifier
	order.PutUint32(t[2:], sectorRoot)
	order.PutUint16(t[6:], 1) // parent directory

	return t
}

func dirRecord(identifier string, sector, size uint32, directory bool) []byte {
	length := dirRecordBase + len(identifier)
	length += length % 2

	r := make([]byte, length)
	r[0] = byte(length)
	putBoth32(r[2:], sector)
	putBoth32(r[10:], size)
	copy(r[18:25], []byte{70, 1, 1, 0, 0, 0, 0}) // 1970-01-01 00:00:00 UTC

	if directory {
		r[25] = flagDirectory
	}

	putBoth16(r[28:], 1)
	r[32] = byte(len(identifier))
	copy(r[33:], identifier)

	return r
}

func putBoth32(b []byte, v uint32) {
	binary.LittleEndian.PutUint32(b, v)
	binary.BigEndian.PutUint32(b[4:], v)
}

func putBoth16(b []byte, v uint16) {
	binary.LittleEndian.PutUint16(b, v)
	binary.BigEndian.PutUint16(b[2:], v)
}

func fillSpaces(b []byte, value string) {
	for i := range b {
		b[i] = ' '
	}

	copy(b, value)
}

func padToSector(b *bytes.Buffer) {
	if rest := b.Len() % sectorSize; rest != 0 {
		b.Write(make([]byte, sectorSize-rest))
	}
}
