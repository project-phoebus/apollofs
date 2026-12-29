package managers

import (
	"encoding/binary"
	"os"

	"github.com/project-phoebus/apollofs/pkg/fs"
)

// The physical bad-spot list a new volume gets: empty, written as
// badspot_$write (saus/common/badspot.pas in source) writes it for a disk
// without bad spots, with the count 0 of the SAU9 build and /etc/invol
// (badspot_empty_count).  Apollo's salvol reads it back with badspot_$read;
// a zeroed area is "no physical bad spot blocks" (0x00210005).

// badspotMagic is the first longword of a logically addressed disk's
// bad-spot header block.
const badspotMagic = 0xFFDFC625

// badspotCopies is how many copies of each list block the area keeps.
const badspotCopies = 5

// emptyCHSBadspotList fills d as the one list block of a disk addressed by
// cylinder, head and sector: one block, no entries, the -1 word at 0x3FC
// and the checksum that makes the block's words sum to 0 (FF01).
func emptyCHSBadspotList(d *[fs.BlockDataSize]byte) {
	d[0] = 1
	copy(d[0x3FC:], []byte{0xFF, 0xFF, 0xFF, 0x01})
}

// emptyLogicalBadspotList fills d as the one list block of a logically
// addressed disk: the -1 word and checksum follow 127 daddrs, at 0x200.
func emptyLogicalBadspotList(d *[fs.BlockDataSize]byte) {
	d[0] = 1
	copy(d[0x200:], []byte{0xFF, 0xFF, 0xFF, 0x01})
}

// writeCHSBadspotList writes the empty list of a Winchester the sau2 invol
// lays out (classes 0x000 to 0x600): block 0 of the list in sector 0 of
// heads 0 to 4 of the badspot cylinder (badspot_$bs_cyl_write's copies,
// one per track).  The rest of the cylinder stays zero.
func writeCHSBadspotList(f *os.File, headers bool, l *fs.PVLabel, clockh uint32) error {
	bpt, heads := int(l.BlocksPerTrack), int(l.TracksPerCylinder)
	bpc := bpt * heads
	cyl := int(l.PhysBadspotDAddr) / bpc
	for h := 0; h < badspotCopies && h < heads; h++ {
		d := fs.DAddr(cyl*bpc + h*bpt)
		b := fs.Block{Header: fs.BlockHeader{LastWritten: clockh, PVBlockDAddr: d}}
		emptyCHSBadspotList(&b.Data)
		if err := fs.WriteBlockTo(f, headers, d, &b); err != nil {
			return err
		}
	}
	return nil
}

// writeLogicalBadspotList writes the empty list of a logically addressed
// (SCSI) disk.  Its area (0x8C, 0xF6 blocks) is five runs of n = size / 5
// blocks: run i's header block at first + i x n (the magic, 5 runs, 0
// entries and the five runs' starts) and its list blocks from
// first + i x n + 1, the first of them the empty list (badspot_$init,
// badspot_$write).
func writeLogicalBadspotList(f *os.File, headers bool, l *fs.PVLabel, clockh uint32) error {
	first := l.PhysBadspotDAddr
	n := fs.DAddr(l.BadspotLen) / badspotCopies
	if first == 0 || n < 2 {
		return nil
	}
	var hdr [fs.BlockDataSize]byte
	binary.BigEndian.PutUint32(hdr[0x0:], badspotMagic)
	binary.BigEndian.PutUint32(hdr[0x4:], badspotCopies)
	for i := 0; i < badspotCopies; i++ {
		binary.BigEndian.PutUint32(hdr[0xC+4*i:], uint32(first+fs.DAddr(i)*n+1))
	}
	for i := fs.DAddr(0); i < badspotCopies; i++ {
		d := first + i*n
		b := fs.Block{Header: fs.BlockHeader{LastWritten: clockh, PVBlockDAddr: d}, Data: hdr}
		if err := fs.WriteBlockTo(f, headers, d, &b); err != nil {
			return err
		}
		b = fs.Block{Header: fs.BlockHeader{LastWritten: clockh, PVBlockDAddr: d + 1}}
		emptyLogicalBadspotList(&b.Data)
		if err := fs.WriteBlockTo(f, headers, d+1, &b); err != nil {
			return err
		}
	}
	return nil
}
