package managers

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/project-phoebus/apollofs/pkg/drives"
	"github.com/project-phoebus/apollofs/pkg/fs"
	"github.com/project-phoebus/apollofs/pkg/uid"
)

func newTestVolume(t *testing.T, blocks int) (string, *Volume) {
	t.Helper()
	dt, err := drives.GetDriveType(0x105)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "test.awd")
	v, err := Format(path, FormatOptions{DriveType: dt, TotalBlocks: blocks, PVName: "TEST", PagingFilePages: 40,
		Now: time.Date(1990, 3, 1, 0, 0, 0, 0, time.UTC)})
	require.NoError(t, err)
	return path, v
}

func requireClean(t *testing.T, v *Volume) *CheckReport {
	t.Helper()
	r, err := v.Check()
	require.NoError(t, err)
	require.Empty(t, r.Problems)
	return r
}

func reopen(t *testing.T, path string, v *Volume) *Volume {
	t.Helper()
	require.NoError(t, v.Close())
	nv, err := Open(path, true)
	require.NoError(t, err)
	return nv
}

func TestFormat(t *testing.T) {
	path, v := newTestVolume(t, 8000)
	r := requireClean(t, v)
	require.Equal(t, 5, r.Dirs) // "/", "//", sys, node_data, system_logs
	l := v.LV.Label
	// a 0x105 disk of 8000 blocks: the volume ends 5 cylinders early
	require.Equal(t, int32(8000-300-1-FirstDataBlock), l.BATHeader.NumBlocksRepresented)
	require.Equal(t, int16(2), l.VTOCHeader.Version)
	v = reopen(t, path, v)
	defer v.Close()
	r = requireClean(t, v)
	require.Equal(t, 5, r.Dirs)
	net, err := v.Names.NetRootUID()
	require.NoError(t, err)
	d, err := v.Names.ReadDir(net)
	require.NoError(t, err)
	require.Len(t, d.Entries, 1)
	require.Equal(t, "node_12345", string(d.Entries[0].Name))
	root, _ := v.Names.RootUID()
	require.Equal(t, root, d.Entries[0].UID)
	re, err := v.VTOC.GetEntryForUID(root)
	require.NoError(t, err)
	require.Equal(t, uint8(2), re.Header.SystemType)
	require.Equal(t, uid.UIDroot, re.Header.DirectoryUID)
	pf, err := v.VTOC.GetEntry(v.LV.Label.VTOCHeader.OSPagingFileVTOCX)
	require.NoError(t, err)
	require.Equal(t, uid.UID{Hi: 0x323}, pf.Header.ObjectTypeDefUID)
	require.Equal(t, uid.Empty, pf.Header.DirectoryUID)
	require.Equal(t, uint32(40*1024), pf.Header.CurrentLength)
	require.Equal(t, uint32(41), pf.Header.BlocksUsed) // 40 pages + a level-1 map block
	require.Equal(t, 7, r.Objects)                     // the five directories, lost+found.list, the paging file
}

func TestFilesRoundTrip(t *testing.T) {
	path, v := newTestVolume(t, 8000)
	free0 := v.LV.Label.BATHeader.NumFreeBlocks
	require.NoError(t, v.Names.MkdirAll("/a/b"))
	rng := rand.New(rand.NewSource(1))
	sizes := []int{0, 1, 1024, 1025, 32 * 1024, 32*1024 + 1, 288 * 1024, 288*1024 + 5, 700 * 1024}
	files := map[string][]byte{}
	for _, n := range sizes {
		data := make([]byte, n)
		rng.Read(data)
		p := fmt.Sprintf("/a/b/f%d", n)
		attrs := DefaultFileAttrs
		attrs[0x0C], attrs[0x0D] = 0, 0
		attrs[0x0E] = 3
		attrs[0x0F] = 0x22 // coff
		_, err := v.Names.WriteFile(p, data, &attrs, false)
		require.NoError(t, err)
		files[p] = data
	}
	requireClean(t, v)
	v = reopen(t, path, v)
	for p, data := range files {
		e, err := v.Names.Stat(p)
		require.NoError(t, err)
		require.Equal(t, uid.UID{Hi: 0x322}, e.Header.ObjectTypeDefUID)
		got, err := v.Files.ReadData(e)
		require.NoError(t, err)
		require.True(t, bytes.Equal(data, got), p)
		require.Equal(t, uint32(len(data)), e.Header.CurrentLength)
		pages := (len(data) + 1023) / 1024
		require.Equal(t, uint32(pages+fmBlocksFor(pages)), e.Header.BlocksUsed)
	}
	// replace keeps the UID and frees the old blocks
	before, _ := v.Names.Resolve("/a/b/f700")
	_, err := v.Names.WriteFile("/a/b/f716800", []byte("short"), nil, true)
	require.NoError(t, err)
	after, err := v.Names.Resolve("/a/b/f716800")
	require.NoError(t, err)
	_ = before
	e, _ := v.Names.Stat("/a/b/f716800")
	require.Equal(t, uint32(1), e.Header.BlocksUsed)
	got, _ := v.Files.ReadData(e)
	require.Equal(t, "short", string(got))
	require.Equal(t, after, e.Header.ObjectUID)
	_, err = v.Names.WriteFile("/a/b/f1", []byte("x"), nil, false)
	require.ErrorIs(t, err, ErrExists)
	requireClean(t, v)
	// remove everything: the free count returns to where it started
	for p := range files {
		require.NoError(t, v.Names.Remove(p))
	}
	require.NoError(t, v.Names.Remove("/a/b"))
	require.NoError(t, v.Names.Remove("/a"))
	requireClean(t, v)
	// "/" may have grown by nothing; only VTOCE blocks that stayed with
	// their partitions are still allocated
	held := 0
	for i := 0; i < int(v.LV.Label.NumPartitions); i++ {
		if v.LV.Label.Partitions[i].StatusVTOCE&0xFFFFFF != 0 {
			held++
		}
	}
	require.InDelta(t, int(free0), int(v.LV.Label.BATHeader.NumFreeBlocks), float64(held+2))
	require.NoError(t, v.Close())
}

func TestLinksAndBigDirectory(t *testing.T) {
	path, v := newTestVolume(t, 8000)
	require.NoError(t, v.Names.CreateLink("/bin", "$(SYSTYPE)/bin", false))
	require.NoError(t, v.Names.CreateLink("/tmp", "`node_data/tmp", false))
	require.Error(t, v.Names.CreateLink("/tmp", "x", false))
	require.NoError(t, v.Names.CreateLink("/tmp", "`node_data/tmp", true))
	_, err := v.Names.Mkdir("/com", nil, nil)
	require.NoError(t, err)
	for i := 0; i < 600; i++ {
		_, err := v.Names.WriteFile(fmt.Sprintf("/com/command_%03d", i), []byte{byte(i)}, nil, false)
		require.NoError(t, err)
	}
	_, err = v.Names.Resolve("/tmp/x")
	require.ErrorIs(t, err, ErrLinkInPath)
	r := requireClean(t, v)
	require.Equal(t, 2, r.Links)
	v = reopen(t, path, v)
	defer v.Close()
	u, err := v.Names.Resolve("/com")
	require.NoError(t, err)
	d, err := v.Names.ReadDir(u)
	require.NoError(t, err)
	require.Len(t, d.Entries, 600)
	require.Greater(t, d.VTOCE.Header.CurrentLength, uint32(1024))
	e, err := v.Names.Stat("/com/command_599")
	require.NoError(t, err)
	got, _ := v.Files.ReadData(e)
	require.Equal(t, []byte{byte(599 % 256)}, got)
	root, _ := v.Names.ReadDir(mustRoot(v.Names))
	require.Equal(t, "`node_data/tmp", string(root.Lookup("tmp").LinkText))
	requireClean(t, v)
}

// Separate opens (separate tool runs) at the same clock must not reuse UIDs.
func TestUIDsUniqueAcrossOpens(t *testing.T) {
	path, v := newTestVolume(t, 8000)
	now := v.Now()
	for i := 0; i < 5; i++ {
		v = reopen(t, path, v)
		v.Now = func() time.Time { return now }
		v.uidGen = NewUIDGenerator(now, DefaultNodeID)
		_, err := v.Names.WriteFile(fmt.Sprintf("/f%d", i), []byte("x"), nil, false)
		require.NoError(t, err)
	}
	requireClean(t, v)
	require.NoError(t, v.Close())
}

func TestSysboot(t *testing.T) {
	_, v := newTestVolume(t, 8000)
	data := bytes.Repeat([]byte{0x4e, 0x71}, 5120)
	require.NoError(t, v.InstallSysboot(data, nil))
	requireClean(t, v)
	e, err := v.Names.Stat("/sysboot")
	require.NoError(t, err)
	require.Equal(t, uid.UIDsysboot, e.Header.ObjectTypeDefUID)
	for i := 0; i < 10; i++ {
		require.Equal(t, fs.DAddr(1+i), e.FileMap0[i])
	}
	require.Equal(t, e.Header.ObjectUID, mustGet(t, v, v.LV.Label.VTOCHeader.SysbootVTOCX).Header.ObjectUID)
	a := DefaultFileAttrs // type nil, as the SR10.2 tape has it
	require.NoError(t, v.InstallSysboot(data[:4000], &a))
	e, err = v.Names.Stat("/sysboot")
	require.NoError(t, err)
	require.Equal(t, uid.UIDsysboot, e.Header.ObjectTypeDefUID)
	requireClean(t, v)
	require.NoError(t, v.Close())
}

func mustGet(t *testing.T, v *Volume, x fs.VTOCX) *fs.VTOCE {
	e, err := v.VTOC.GetEntry(x)
	require.NoError(t, err)
	return e
}

// The reference SR10.3 volume, when present, must read cleanly.
func TestReferenceVolume(t *testing.T) {
	ref := os.Getenv("APOLLOFS_REF_VOLUME")
	if ref == "" {
		t.Skip("set APOLLOFS_REF_VOLUME to an SR10 image to check it")
	}
	v, err := Open(ref, false)
	require.NoError(t, err)
	defer v.Close()
	e, err := v.Names.Stat("/com/sh")
	require.NoError(t, err)
	_, err = v.Files.ReadData(e)
	require.NoError(t, err)
	d, err := v.Names.ReadDir(mustRoot(v.Names))
	require.NoError(t, err)
	require.NotNil(t, d.Lookup("sau2"))
}

// TestHashUIDKinds checks every hash type against vtoc_$hash_uid /
// UID_$HASH (domain_os/vtoc/uid_cache.c, uid/hash.c): each folds to 16 bits
// before the divu.w.
func TestHashUIDKinds(t *testing.T) {
	lv := &fs.LogicalVolume{}
	vm := NewVTOCManager(lv, nil)
	lv.Label.VTOCHeader.VTOCSizeInBlocks = 401
	u := uid.UID{Hi: 0x12345678, Lo: 0x9ABCDEF0}
	fold := func(x uint32) uint32 { return (x>>16 ^ x&0xFFFF) & 0xFFFF }
	lv.Label.VTOCHeader.Version = 0
	require.Equal(t, fold(u.Hi^u.Lo)%401, vm.hashUID(u))
	lv.Label.VTOCHeader.Version = 2
	require.Equal(t, fold(u.Hi*2+1)%401, vm.hashUID(u))
	lv.Label.VTOCHeader.Version = 3
	require.Equal(t, fold(u.Hi)%401, vm.hashUID(u))
}

// 2,000 long names need a three-level directory B-tree; list and check
// must agree.
func TestHugeDirectory(t *testing.T) {
	path, v := newTestVolume(t, 8000)
	nBkt := v.LV.Label.VTOCHeader.VTOCBlocksUsed
	_, err := v.Names.Mkdir("/d", nil, nil)
	require.NoError(t, err)
	for i := 0; i < 2000; i++ {
		_, err := v.Names.WriteFile(fmt.Sprintf("/d/a_longer_file_name_%04d", i), []byte{byte(i)}, nil, false)
		require.NoError(t, err)
	}
	r := requireClean(t, v)
	require.Equal(t, 2008, r.Objects) // invol's 6, /d, 2000 files, paging file
	// 22 bucket blocks hold 87 x 20 slots: some chains overflowed
	require.Greater(t, v.LV.Label.VTOCHeader.VTOCBlocksUsed, nBkt)
	v = reopen(t, path, v)
	defer v.Close()
	u, err := v.Names.Resolve("/d")
	require.NoError(t, err)
	d, err := v.Names.ReadDir(u)
	require.NoError(t, err)
	require.Len(t, d.Entries, 2000)
	for i, e := range d.Entries {
		require.Equal(t, fmt.Sprintf("a_longer_file_name_%04d", i), string(e.Name))
	}
	e, err := v.Names.Stat("/d/a_longer_file_name_1234")
	require.NoError(t, err)
	got, _ := v.Files.ReadData(e)
	require.Equal(t, []byte{byte(1234 % 256)}, got)
	requireClean(t, v)
}

func freeSet(v *Volume) map[fs.DAddr]bool {
	out := map[fs.DAddr]bool{}
	h := v.LV.Label.BATHeader
	for d := h.BlockNumOfFirstBATBit; d < h.BlockNumOfFirstBATBit+fs.DAddr(h.NumBlocksRepresented); d++ {
		if v.BAT.IsFree(d) {
			out[d] = true
		}
	}
	return out
}

// rm and --replace give back exactly the blocks the object owned: data
// pages, level-1/level-2 file-map blocks, and pages a kernel left past
// CurrentLength (VTOCE_$TRUNCATE frees the whole map).
func TestRemoveAndReplaceFreeExactly(t *testing.T) {
	_, v := newTestVolume(t, 8000)
	defer v.Close()
	_, err := v.Names.Mkdir("/d", nil, nil)
	require.NoError(t, err)
	_, err = v.Names.WriteFile("/d/keep", []byte("k"), nil, false) // VTOCE block with room stays put
	require.NoError(t, err)
	big := bytes.Repeat([]byte{0xA5}, 300*1024) // 300 pages: direct, level 1, level 2
	_, err = v.Names.WriteFile("/d/big", big, nil, false)
	require.NoError(t, err)
	e, err := v.Names.Stat("/d/big")
	require.NoError(t, err)
	m, fmb, err := v.VTOC.FileMap(e)
	require.NoError(t, err)
	owned := map[fs.DAddr]bool{}
	for _, d := range append(m, fmb...) {
		owned[d] = true
	}
	require.Len(t, owned, 300+3)
	require.Equal(t, uint32(303), e.Header.BlocksUsed)

	// replace with one page: 302 blocks come back, one is reused
	before := freeSet(v)
	_, err = v.Names.WriteFile("/d/big", []byte("small"), nil, true)
	require.NoError(t, err)
	requireClean(t, v)
	after := freeSet(v)
	require.Equal(t, len(before)+302, len(after))
	for d := range after {
		require.True(t, before[d] || owned[d], "block %d freed but not owned", d)
	}

	// a kernel-truncated object: length 1 page, 40 pages still mapped
	_, err = v.Names.WriteFile("/d/big", bytes.Repeat([]byte{1}, 40*1024), nil, true)
	require.NoError(t, err)
	x, err := v.VTOC.GetIndexForUID(e.Header.ObjectUID)
	require.NoError(t, err)
	e = mustGet(t, v, x)
	m, fmb, err = v.VTOC.FileMap(e)
	require.NoError(t, err)
	owned = map[fs.DAddr]bool{}
	for _, d := range append(m, fmb...) {
		owned[d] = true
	}
	require.Len(t, owned, 41)
	e.Header.CurrentLength = 100
	require.NoError(t, v.VTOC.PutEntry(x, e))
	requireClean(t, v)

	before = freeSet(v)
	require.NoError(t, v.Names.Remove("/d/big"))
	after = freeSet(v)
	require.Equal(t, len(before)+41, len(after))
	for d := range owned {
		require.True(t, after[d], "block %d still allocated", d)
	}
	require.Equal(t, int32(len(after)), v.LV.Label.BATHeader.NumFreeBlocks)
	requireClean(t, v)
}

// check finds a UID whose bucket slot sits off its hash chain (the kernel
// could not look it up).
func TestCheckCatchesMisplacedBucketSlot(t *testing.T) {
	_, v := newTestVolume(t, 8000)
	defer v.Close()
	u, err := v.Names.WriteFile("/f", []byte("x"), nil, false)
	require.NoError(t, err)
	x, err := v.VTOC.GetIndexForUID(u)
	require.NoError(t, err)
	blk, bkt, err := v.VTOC.bucketFor(u)
	require.NoError(t, err)
	// drop the slot from its chain
	require.NoError(t, v.VTOC.walkBuckets(u, func(b *fs.Block, s bucketSlot, su uid.UID, sx fs.VTOCX) (bool, error) {
		if su == u && sx == x {
			o := slotOff(s.bkt, s.slot)
			copy(b.Data[o:o+12], make([]byte, 12))
			return true, v.LV.WriteBlock(s.block, b)
		}
		return false, nil
	}))
	// and park it in the last slot of another bucket
	other := (bkt + 1) % bucketsPerBlock
	b, err := v.LV.ReadBlock(blk)
	require.NoError(t, err)
	o := slotOff(other, bucketSlots-1)
	binary.BigEndian.PutUint32(b.Data[o:], u.Hi)
	binary.BigEndian.PutUint32(b.Data[o+4:], u.Lo)
	binary.BigEndian.PutUint32(b.Data[o+8:], uint32(x))
	require.NoError(t, v.LV.WriteBlock(blk, b))
	r, err := v.Check()
	require.NoError(t, err)
	require.Contains(t, strings.Join(r.Problems, "\n"), "is not on its hash bucket's chain")
}

// A file with several names (RefCount above 1, as Apollo's install leaves
// vi, view and edit of ex) loses only the name rm is given; its last name
// takes the object and its blocks.  New objects count their one name, and
// a replace keeps the count whatever the attribute image says.
func TestRemoveOneOfSeveralNames(t *testing.T) {
	path, v := newTestVolume(t, 8000)
	_, err := v.Names.Mkdir("/d", nil, nil)
	require.NoError(t, err)
	data := bytes.Repeat([]byte{0x5A}, 40*1024)
	u, err := v.Names.WriteFile("/d/ex", data, nil, false)
	require.NoError(t, err)
	e, err := v.Names.Stat("/d/ex")
	require.NoError(t, err)
	require.Equal(t, uint16(1), e.Header.RefCount)
	d, err := v.Names.Stat("/d")
	require.NoError(t, err)
	require.Equal(t, uint16(1), d.Header.RefCount)
	m, fmb, err := v.VTOC.FileMap(e)
	require.NoError(t, err)
	owned := append(m, fmb...)
	require.Len(t, owned, 40+1)

	// a second and third name in the same directory, as Apollo's install makes them
	dir, err := v.Names.ReadDir(e.Header.DirectoryUID)
	require.NoError(t, err)
	for _, n := range []string{"vi", "view"} {
		dir.Entries = append(dir.Entries, fs.DirEnt{Type: fs.DirEntryObject, Name: []byte(n), UID: u})
	}
	require.NoError(t, v.Names.WriteDir(dir))
	x, err := v.VTOC.GetIndexForUID(u)
	require.NoError(t, err)
	e.Header.RefCount = 3
	require.NoError(t, v.VTOC.PutEntry(x, e))

	// a replace from an attribute image that counts 9 names keeps 3
	a := Attrs(e.Attrs())
	binary.BigEndian.PutUint16(a[0x74:], 9)
	_, err = v.Names.WriteFile("/d/vi", data, &a, true)
	require.NoError(t, err)
	require.Equal(t, uint16(3), mustGet(t, v, x).Header.RefCount)
	requireClean(t, v)

	held := freeSet(v)
	require.NoError(t, v.Names.Remove("/d/ex"))
	v = reopen(t, path, v)
	defer func() { v.Close() }()
	e, err = v.Names.Stat("/d/vi")
	require.NoError(t, err)
	require.Equal(t, u, e.Header.ObjectUID)
	require.Equal(t, uint16(2), e.Header.RefCount)
	got, err := v.Files.ReadData(e)
	require.NoError(t, err)
	require.Equal(t, data, got)
	_, err = v.Names.Stat("/d/ex")
	require.Error(t, err)
	requireClean(t, v)

	require.NoError(t, v.Names.Remove("/d/view"))
	require.Equal(t, uint16(1), mustGet(t, v, x).Header.RefCount)
	require.Equal(t, held, freeSet(v), "no block freed while names remain")
	require.NoError(t, v.Names.Remove("/d/vi"))
	_, err = v.VTOC.GetIndexForUID(u)
	require.Error(t, err)
	after := freeSet(v)
	for _, b := range owned {
		require.True(t, after[b], "block %d still allocated", b)
	}
	require.Equal(t, int32(len(after)), v.LV.Label.BATHeader.NumFreeBlocks)
	requireClean(t, v)
}

// rm of one of ex's names on a copy of a volume Apollo's install made
// (APOLLOFS_SR102_VOLUME, the dn3500 SR10.2 image) keeps ex and its other
// names, one count lower.
func TestRemoveHardLinkOnApolloVolume(t *testing.T) {
	src := os.Getenv("APOLLOFS_SR102_VOLUME")
	if src == "" {
		t.Skip("set APOLLOFS_SR102_VOLUME to a copy of Apollo's SR10.2 dn3500 image")
	}
	b, err := os.ReadFile(src)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "sr102.awd")
	require.NoError(t, os.WriteFile(path, b, 0o644))
	b = nil

	v, err := Open(path, true)
	require.NoError(t, err)
	ex, err := v.Names.Stat("/bsd4.3/usr/ucb/ex")
	require.NoError(t, err)
	require.Equal(t, "c0012345.61473231", ex.Header.ObjectUID.String())
	require.Equal(t, uint16(7), ex.Header.RefCount)
	want, err := v.Files.ReadData(ex)
	require.NoError(t, err)
	m, fmb, err := v.VTOC.FileMap(ex)
	require.NoError(t, err)
	owned := append(m, fmb...)

	require.NoError(t, v.Names.Remove("/bsd4.3/usr/ucb/vi"))
	v = reopen(t, path, v)
	defer func() { v.Close() }()
	_, err = v.Names.Stat("/bsd4.3/usr/ucb/vi")
	require.Error(t, err)
	for _, n := range []string{"ex", "view", "edit"} {
		e, err := v.Names.Stat("/bsd4.3/usr/ucb/" + n)
		require.NoError(t, err, n)
		require.Equal(t, ex.Header.ObjectUID, e.Header.ObjectUID, n)
		require.Equal(t, uint16(6), e.Header.RefCount, n)
		got, err := v.Files.ReadData(e)
		require.NoError(t, err)
		require.Equal(t, want, got, n)
	}
	// the directory may repack into fewer pages; ex keeps every block
	free := freeSet(v)
	for _, d := range owned {
		require.False(t, free[d], "ex's block %d freed", d)
	}
	e, err := v.Names.Stat("/bsd4.3/usr/ucb/ex")
	require.NoError(t, err)
	m2, fmb2, err := v.VTOC.FileMap(e)
	require.NoError(t, err)
	require.Equal(t, owned, append(m2, fmb2...))

	// and ln puts a name back: 7 again, and check finds every count right
	require.NoError(t, v.Names.Link("/bsd4.3/usr/ucb/ex", "/bsd4.3/usr/ucb/vi"))
	e, err = v.Names.Stat("/bsd4.3/usr/ucb/vi")
	require.NoError(t, err)
	require.Equal(t, ex.Header.ObjectUID, e.Header.ObjectUID)
	require.Equal(t, uint16(7), e.Header.RefCount)
	r, err := v.Check()
	require.NoError(t, err)
	for _, p := range r.Problems {
		require.NotContains(t, p, "RefCount")
		require.False(t, strings.HasPrefix(p, "/bsd4.3/usr/ucb/"), p)
	}
}

// ln gives a file another name: one UID, RefCount one up; check counts the
// names, rm takes them one at a time, and copyin -r through any name keeps
// the object and its count.
func TestLink(t *testing.T) {
	path, v := newTestVolume(t, 8000)
	for _, d := range []string{"/a", "/b"} {
		_, err := v.Names.Mkdir(d, nil, nil)
		require.NoError(t, err)
	}
	u, err := v.Names.WriteFile("/a/ex", []byte("ex"), nil, false)
	require.NoError(t, err)
	require.NoError(t, v.Names.Link("/a/ex", "/a/vi"))
	require.NoError(t, v.Names.Link("/a/vi", "/b/view")) // through another name, in another directory
	require.ErrorIs(t, v.Names.Link("/a/ex", "/b/view"), ErrExists)
	require.ErrorIs(t, v.Names.Link("/a", "/b/a"), ErrIsDir)
	require.NoError(t, v.Names.CreateLink("/a/soft", "/a/ex", false))
	require.Error(t, v.Names.Link("/a/soft", "/b/soft"))
	v = reopen(t, path, v)
	defer func() { v.Close() }()
	for _, n := range []string{"/a/ex", "/a/vi", "/b/view"} {
		e, err := v.Names.Stat(n)
		require.NoError(t, err, n)
		require.Equal(t, u, e.Header.ObjectUID, n)
		require.Equal(t, uint16(3), e.Header.RefCount, n)
	}
	r := requireClean(t, v)
	require.Equal(t, 2, r.ExtraNames)

	// copyin -r through one name: every name sees it, the count stays
	a := DefaultFileAttrs
	_, err = v.Names.WriteFile("/b/view", []byte("new ex"), &a, true)
	require.NoError(t, err)
	e, err := v.Names.Stat("/a/ex")
	require.NoError(t, err)
	require.Equal(t, uint16(3), e.Header.RefCount)
	got, err := v.Files.ReadData(e)
	require.NoError(t, err)
	require.Equal(t, []byte("new ex"), got)
	requireClean(t, v)

	// a wrong count is a problem; 0 for one name (older apollofs) a notice
	x, err := v.VTOC.GetIndexForUID(u)
	require.NoError(t, err)
	e.Header.RefCount = 2
	require.NoError(t, v.VTOC.PutEntry(x, e))
	r, err = v.Check()
	require.NoError(t, err)
	require.Equal(t, []string{"/a/ex: RefCount 2 but 3 names"}, r.Problems)
	e.Header.RefCount = 3
	require.NoError(t, v.VTOC.PutEntry(x, e))

	for _, n := range []string{"/a/ex", "/b/view"} {
		require.NoError(t, v.Names.Remove(n))
		requireClean(t, v)
	}
	_, err = v.Names.Stat("/a/vi")
	require.NoError(t, err) // its parent pointer still names /a, where vi is
	require.NoError(t, v.Names.Remove("/a/vi"))
	_, err = v.VTOC.GetIndexForUID(u)
	require.Error(t, err)

	old, err := v.Names.WriteFile("/a/old", []byte("old"), nil, false)
	require.NoError(t, err)
	x, err = v.VTOC.GetIndexForUID(old)
	require.NoError(t, err)
	e = mustGet(t, v, x)
	e.Header.RefCount = 0
	require.NoError(t, v.VTOC.PutEntry(x, e))
	dx, err := v.VTOC.GetIndexForUID(mustResolve(t, v, "/b"))
	require.NoError(t, err)
	de := mustGet(t, v, dx)
	de.Header.RefCount = 0
	require.NoError(t, v.VTOC.PutEntry(dx, de))
	r = requireClean(t, v)
	require.Equal(t, 2, r.UncountedNames)
	require.NoError(t, v.Names.Link("/a/old", "/b/old")) // 0 counts as its one name
	require.Equal(t, uint16(2), mustGet(t, v, x).Header.RefCount)
	r = requireClean(t, v)
	require.Equal(t, 1, r.UncountedNames) // /b
}

func mustResolve(t *testing.T, v *Volume, p string) uid.UID {
	t.Helper()
	u, err := v.Names.Resolve(p)
	require.NoError(t, err)
	return u
}

// A partition whose VTOCE chain starts at a full block that chains to
// itself (a volume the kernel did not dismount: the label's chain is older
// than the block) still takes new objects: the allocator steps past full
// blocks and, finding none with room, starts a new one.  A header count the
// entries in use contradict is put right.
func TestAllocateEntryPastFullChainHead(t *testing.T) {
	path, v := newTestVolume(t, 8000)
	_, err := v.Names.Mkdir("/d", nil, nil)
	require.NoError(t, err)
	var head fs.DAddr
	for i := 0; ; i++ {
		u, err := v.Names.WriteFile(fmt.Sprintf("/d/f%d", i), []byte("x"), nil, false)
		require.NoError(t, err)
		x, err := v.VTOC.GetIndexForUID(u)
		require.NoError(t, err)
		if head == 0 {
			head = x.BlockDAddr()
		}
		b, err := v.LV.ReadBlock(head)
		require.NoError(t, err)
		full := true
		for k := 0; k < vtocesPerBlock; k++ {
			if binary.BigEndian.Uint16(b.Data[vtoceBlockEntryOff+k*vtoceSize+2:])&fs.VTOCEFlagInUse == 0 {
				full = false
			}
		}
		if full {
			break
		}
		require.Less(t, i, 3)
	}
	p := v.BAT.PartitionIndex(head)
	require.GreaterOrEqual(t, p, 0)
	l := &v.LV.Label
	b, err := v.LV.ReadBlock(head)
	require.NoError(t, err)
	binary.BigEndian.PutUint32(b.Data[0:], uint32(head)) // next: itself
	require.NoError(t, v.LV.WriteBlock(head, b))
	l.Partitions[p].StatusVTOCE = l.Partitions[p].StatusVTOCE&0xFF000000 | uint32(head)
	v = reopen(t, path, v)
	defer func() { v.Close() }()

	u, err := v.Names.WriteFile("/d/salvol", []byte("salvol"), nil, false)
	require.NoError(t, err)
	x, err := v.VTOC.GetIndexForUID(u)
	require.NoError(t, err)
	require.NotEqual(t, head, x.BlockDAddr())
	chain := fs.DAddr(v.LV.Label.Partitions[p].StatusVTOCE & 0xFFFFFF)
	require.Equal(t, x.BlockDAddr(), chain)
	requireClean(t, v)

	// a block with room but a header count of 42
	b, err = v.LV.ReadBlock(chain)
	require.NoError(t, err)
	binary.BigEndian.PutUint16(b.Data[4:], 42)
	require.NoError(t, v.LV.WriteBlock(chain, b))
	_, err = v.Names.WriteFile("/d/salvol2", []byte("2"), nil, false)
	require.NoError(t, err)
	requireClean(t, v)
}

// A page whose file-map entry has bit 31 set was reserved but never written
// (the kernel stopped first): it reads as zeros, whatever the block holds,
// in the VTOCE's own map and in a file-map block; check counts it and still
// owns its block; rm frees it.
func TestReservedPagesReadAsZeros(t *testing.T) {
	_, v := newTestVolume(t, 8000)
	defer v.Close()
	data := bytes.Repeat([]byte{0xEE}, 40*1024) // 32 direct pages, 8 through a level-1 block
	u, err := v.Names.WriteFile("/f", data, nil, false)
	require.NoError(t, err)
	x, err := v.VTOC.GetIndexForUID(u)
	require.NoError(t, err)
	e := mustGet(t, v, x)
	e.FileMap0[3] |= 0x80000000
	require.NoError(t, v.VTOC.PutEntry(x, e))
	fm1 := e.FileMap1Ptr & 0x7FFFFFFF
	b, err := v.LV.ReadBlock(fm1)
	require.NoError(t, err)
	d := binary.BigEndian.Uint32(b.Data[2*4:]) // page 34
	binary.BigEndian.PutUint32(b.Data[2*4:], d|0x80000000)
	require.NoError(t, v.LV.WriteBlock(fm1, b))

	got, err := v.Files.ReadData(mustGet(t, v, x))
	require.NoError(t, err)
	want := append([]byte(nil), data...)
	copy(want[3*1024:4*1024], make([]byte, 1024))
	copy(want[34*1024:35*1024], make([]byte, 1024))
	require.Equal(t, want, got)

	r := requireClean(t, v)
	require.Equal(t, 2, r.ReservedPages)
	before := freeSet(v)
	require.NoError(t, v.Names.Remove("/f"))
	after := freeSet(v)
	require.Equal(t, len(before)+41, len(after))
	require.True(t, after[fs.DAddr(d)])
	requireClean(t, v)
}
