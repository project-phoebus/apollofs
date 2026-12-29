package managers

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/project-phoebus/apollofs/pkg/drives"
	"github.com/project-phoebus/apollofs/pkg/fs"
)

// The badspot manager's statuses badspotRead returns (badspot.pas).
const (
	bsOK          = 0
	bsBadChecksum = 0x00210001
	bsBadCount    = 0x00210002
	bsNoMinusOne  = 0x00210003
	bsNoBlocks    = 0x00210005
	bsDuplicate   = 0x00210007
)

// badspotRead is badspot_$read and badspot_$read_lv (source's
// saus/common/badspot.pas) over a closed image: the physical list's
// entries and the LV label's, or the status they stop with.  The
// physical list's block 0 is read from its first copy.
func badspotRead(t *testing.T, path string, headers bool, l *fs.PVLabel) (int, uint32) {
	t.Helper()
	f, err := os.Open(path)
	require.NoError(t, err)
	defer f.Close()
	read := func(d fs.DAddr) []byte {
		b := make([]byte, fs.BlockBytes(headers))
		_, err := f.ReadAt(b, int64(d)*fs.BlockBytes(headers))
		require.NoError(t, err)
		if headers {
			b = b[fs.BlockHeaderSize:]
		}
		return b
	}
	be16 := func(b []byte, o int) uint16 { return binary.BigEndian.Uint16(b[o:]) }
	be32 := func(b []byte, o int) uint32 { return binary.BigEndian.Uint32(b[o:]) }
	logical := l.DriveType&0x7F00 == drives.SCSIClass
	first := l.PhysBadspotDAddr

	var listBlock fs.DAddr
	if logical {
		found := false
		size := fs.DAddr(l.BadspotLen)
		for d := first; d < first+size; d++ {
			if b := read(d); be32(b, 0) == badspotMagic {
				listBlock = fs.DAddr(be32(b, 0xC)) // run 0, block 0
				found = true
				break
			}
		}
		if !found {
			return 0, bsNoBlocks
		}
	} else {
		bpc := fs.DAddr(l.BlocksPerTrack) * fs.DAddr(l.TracksPerCylinder)
		listBlock = first / bpc * bpc // track 0, sector 0
	}
	b := read(listBlock)
	var sum uint16
	for i := 0; i < 512; i++ {
		sum += be16(b, 2*i)
	}
	minusOne := 0x3FC
	if logical {
		minusOne = 0x200
	}
	switch {
	case sum != 0:
		return 0, bsNoBlocks // read_blk fails (bad checksum) on member 0
	case b[1] > 127:
		return 0, bsNoBlocks
	case be16(b, minusOne) != 0xFFFF:
		return 0, bsNoBlocks
	}
	seen := map[uint32]bool{}
	n := 0
	for e := 0; e < int(b[1]); e++ {
		var da uint32
		if logical {
			da = be32(b, 4+4*e)
		} else {
			da = be32(b, 4+8*e) // cylinder and head; enough to tell entries apart
		}
		if seen[da] {
			return n, bsDuplicate
		}
		seen[da] = true
		n++
	}

	// the LV label's list: from its last longword down to a -1
	lv := read(fs.DAddr(l.LVDAddr[0]))
	for i := 255; i > 0; i-- {
		e := int32(be32(lv, 4*i))
		if e == -1 {
			break
		}
		if e == -2 {
			t.Fatalf("LV label names an extension block")
		}
		if e != 0 {
			if seen[uint32(e)] {
				return n, bsDuplicate
			}
			seen[uint32(e)] = true
			n++
		}
	}
	return n, bsOK
}

// Every new volume carries an empty physical bad-spot list Apollo's
// badspot_$read takes (a zeroed area is 0x00210005) and an LV label whose
// list ends in -1 at 0x3FC, as Apollo's invol writes them: a SCSI disk's
// five header blocks and runs, an ESDI and a sau2 Winchester's list in
// sector 0 of the badspot cylinder's first five tracks.
func TestNewVolumesHaveAnEmptyBadspotList(t *testing.T) {
	now := time.Date(1990, 3, 1, 0, 0, 0, 0, time.UTC)
	scsi := drives.SCSIDisk{Cylinders: 40, Heads: 4, SectorsPerTrack: 32}
	for _, c := range []struct {
		name  string
		dtype int16
		scsi  *drives.SCSIDisk
	}{
		{"sau2 0x105", 0x105, nil},
		{"sau2 0x103", 0x103, nil},
		{"esdi 0x504", 0x504, nil},
		{"scsi", 0, &scsi},
	} {
		t.Run(c.name, func(t *testing.T) {
			opt := FormatOptions{PVName: "TEST", PagingFilePages: 40, Now: now}
			if c.scsi != nil {
				d := *c.scsi
				opt.SCSI = &d
			} else {
				dt, err := drives.GetDriveType(c.dtype)
				require.NoError(t, err)
				opt.DriveType = dt
			}
			path := filepath.Join(t.TempDir(), "v.img")
			v, err := Format(path, opt)
			require.NoError(t, err)
			requireClean(t, v)
			l, headers := v.PV.Label, v.PV.Headers
			require.NoError(t, v.Close())

			n, st := badspotRead(t, path, headers, &l)
			require.Equal(t, uint32(bsOK), st)
			require.Equal(t, 0, n)

			f, err := os.Open(path)
			require.NoError(t, err)
			lv := make([]byte, fs.BlockBytes(headers))
			_, err = f.ReadAt(lv, int64(l.LVDAddr[0])*fs.BlockBytes(headers))
			require.NoError(t, err)
			f.Close()
			if headers {
				lv = lv[fs.BlockHeaderSize:]
			}
			require.Equal(t, uint32(lvLabelMagic), binary.BigEndian.Uint32(lv[0x3F8:]))
			require.Equal(t, uint32(0xFFFFFFFF), binary.BigEndian.Uint32(lv[0x3FC:]))

			// what volumes before had: the area zeroed
			raw, err := os.ReadFile(path)
			require.NoError(t, err)
			bb := fs.BlockBytes(headers)
			start := int64(l.PhysBadspotDAddr) * bb
			end := start + int64(l.BlocksPerTrack)*int64(l.TracksPerCylinder)*bb
			if c.scsi != nil {
				end = start + int64(l.BadspotLen)*bb
			}
			for i := start; i < end; i++ {
				raw[i] = 0
			}
			old := filepath.Join(t.TempDir(), "old.img")
			require.NoError(t, os.WriteFile(old, raw, 0o644))
			_, st = badspotRead(t, old, headers, &l)
			require.Equal(t, uint32(bsNoBlocks), st)
		})
	}
}
