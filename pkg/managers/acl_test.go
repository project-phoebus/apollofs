package managers

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/project-phoebus/apollofs/pkg/fs"
	"github.com/project-phoebus/apollofs/pkg/uid"
)

// aclOf returns the ACL object that the file p holds at 0x88.
func aclOf(t *testing.T, v *Volume, p string) (*fs.VTOCE, *fs.VTOCE) {
	t.Helper()
	e, err := v.Names.Stat(p)
	require.NoError(t, err)
	require.NotEqual(t, uid.Empty, e.Header.ObjectACLUID, "%s has no ACL object", p)
	ae, err := v.VTOC.GetEntryForUID(e.Header.ObjectACLUID)
	require.NoError(t, err)
	return e, ae
}

// subsys-mgr gives a file an ACL object of its own in the SR10.2 form and
// takes w out of its rights; check follows 0x88; --like copies the ACL, -r
// keeps it, and rm frees it with the file's last name.
func TestSubsysManagerMark(t *testing.T) {
	path, v := newTestVolume(t, 8000)
	_, err := v.Names.Mkdir("/com", nil, nil)
	require.NoError(t, err)
	a := DefaultFileAttrs
	a[0x60], a[0x61], a[0x62], a[0x63] = 0x1f, 0x07, 0x10, 0x0f // pwrx with w
	_, err = v.Names.WriteFile("/com/login", []byte("login"), &a, false)
	require.NoError(t, err)
	require.NoError(t, v.Names.SetSubsysManager("/com/login", UIDLoginSubsys))
	v = reopen(t, path, v)
	defer func() { v.Close() }()

	e, ae := aclOf(t, v, "/com/login")
	require.Equal(t, []byte{0x1d, 0x05, 0x10, 0x0d}, e.Header.Rights[:4], "w out of all four")
	h := ae.Header
	require.Equal(t, uint8(1), h.Version)
	require.Equal(t, uint8(aclSubType), h.SystemType)
	require.Equal(t, uint16(aclVTOCEFlags), h.Flags)
	require.Equal(t, uid.Empty, h.ObjectTypeDefUID)
	require.Equal(t, uint32(pageBytes), h.CurrentLength)
	require.Equal(t, uint32(1), h.BlocksUsed)
	require.Equal(t, e.Header.ObjectUID, h.DirectoryUID)
	require.Equal(t, uint16(1), h.RefCount)
	page, err := v.Files.ReadData(ae)
	require.NoError(t, err)
	require.Equal(t, subsysPage(UIDLoginSubsys), page)
	m, _, err := v.VTOC.FileMap(ae)
	require.NoError(t, err)
	b, err := v.LV.ReadBlock(m[0])
	require.NoError(t, err)
	require.Equal(t, int32(aclSubType<<16), b.Header.BlockSystemTypes)
	r := requireClean(t, v)
	require.Equal(t, 1, r.ACLs)

	// marking again keeps the object and writes the subsystem into it
	other := uid.UID{Hi: 0x123}
	require.NoError(t, v.Names.SetSubsysManager("/com/login", other))
	_, ae2 := aclOf(t, v, "/com/login")
	require.Equal(t, ae.Header.ObjectUID, ae2.Header.ObjectUID)
	page, _ = v.Files.ReadData(ae2)
	require.Equal(t, subsysPage(other), page)
	require.NoError(t, v.Names.SetSubsysManager("/com/login", UIDLoginSubsys))

	// --like: an ACL object of its own, with the same page
	la := Attrs(e.Attrs())
	_, err = v.Names.WriteFile("/com/login2", []byte("login2"), &la, false)
	require.NoError(t, err)
	require.NoError(t, v.Names.CopyACL("/com/login2", "/com/login"))
	e2, ae2 := aclOf(t, v, "/com/login2")
	m2, _, err := v.VTOC.FileMap(ae2)
	require.NoError(t, err)
	aclPages := []fs.DAddr{m[0], m2[0]}
	require.NotEqual(t, ae.Header.ObjectUID, ae2.Header.ObjectUID)
	require.Equal(t, e2.Header.ObjectUID, ae2.Header.DirectoryUID)
	page, _ = v.Files.ReadData(ae2)
	require.Equal(t, subsysPage(UIDLoginSubsys), page)
	require.Equal(t, e.Header.Rights, e2.Header.Rights)
	// CopyACL leaves a file that has one alone
	require.NoError(t, v.Names.CopyACL("/com/login2", "/com/login"))
	_, ae3 := aclOf(t, v, "/com/login2")
	require.Equal(t, ae2.Header.ObjectUID, ae3.Header.ObjectUID)

	// -r keeps the mark, even with attributes from an unmarked image
	_, err = v.Names.WriteFile("/com/login", []byte("login, again"), &DefaultFileAttrs, true)
	require.NoError(t, err)
	_, ae3 = aclOf(t, v, "/com/login")
	require.Equal(t, ae.Header.ObjectUID, ae3.Header.ObjectUID)
	r = requireClean(t, v)
	require.Equal(t, 2, r.ACLs)

	// rm of one of two names keeps the ACL; the last name frees it
	require.NoError(t, v.Names.Link("/com/login2", "/com/login3"))
	require.NoError(t, v.Names.Remove("/com/login2"))
	_, ae3 = aclOf(t, v, "/com/login3")
	require.Equal(t, ae2.Header.ObjectUID, ae3.Header.ObjectUID)
	requireClean(t, v)
	require.NoError(t, v.Names.Remove("/com/login3"))
	_, err = v.VTOC.GetIndexForUID(ae2.Header.ObjectUID)
	require.Error(t, err, "ACL object outlived its file")
	require.NoError(t, v.Names.Remove("/com/login"))
	_, err = v.VTOC.GetIndexForUID(ae.Header.ObjectUID)
	require.Error(t, err, "ACL object outlived its file")
	r = requireClean(t, v)
	require.Equal(t, 0, r.ACLs)
	free := freeSet(v)
	for _, d := range aclPages {
		require.True(t, free[d], "ACL page block %d not freed", d)
	}
}

// check follows a mark to a missing object or one of the wrong kind.
func TestCheckFollowsACLMark(t *testing.T) {
	_, v := newTestVolume(t, 8000)
	defer v.Close()
	_, err := v.Names.WriteFile("/f", []byte("f"), nil, false)
	require.NoError(t, err)
	_, err = v.Names.WriteFile("/g", []byte("g"), nil, false)
	require.NoError(t, err)
	x, e, err := v.Names.fileEntry("/f")
	require.NoError(t, err)
	e.Header.ObjectACLUID = uid.UID{Hi: 0x1234, Lo: 0x5678}
	require.NoError(t, v.VTOC.PutEntry(x, e))
	r, err := v.Check()
	require.NoError(t, err)
	require.Len(t, r.Problems, 1)
	require.Contains(t, r.Problems[0], "has no VTOC bucket entry")

	g, err := v.Names.Stat("/g")
	require.NoError(t, err)
	e.Header.ObjectACLUID = g.Header.ObjectUID
	require.NoError(t, v.VTOC.PutEntry(x, e))
	r, err = v.Check()
	require.NoError(t, err)
	require.Len(t, r.Problems, 1)
	require.Contains(t, r.Problems[0], "also a named object")
}

// Apollo's own marks on its SR10.2 install: check accounts for all eight
// ACL objects, and subsys-mgr writes what Apollo's installer wrote on
// /com/login, but for UIDs, times and where the blocks are.
func TestManagerMarkOnApolloVolume(t *testing.T) {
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
	defer func() { v.Close() }()
	r, err := v.Check()
	require.NoError(t, err)
	require.Equal(t, 8, r.ACLs)
	for _, p := range r.Problems {
		require.NotContains(t, p, "ACL", p)
	}

	for _, p := range []string{"/com/login", "/sys/subsys/login", "/sys/spm/spmlogin", "/sys/siologin/siologin"} {
		theirs, theirACL := aclOf(t, v, p)
		data, err := v.Files.ReadData(theirs)
		require.NoError(t, err)
		// the attributes they had before the mark: w back in
		a := Attrs(theirs.Attrs())
		for i := 0; i < 4; i++ {
			if a[0x60+i]&0x10 == 0 && a[0x60+i]&0x04 != 0 {
				a[0x60+i] |= rightsWriteBit
			}
		}
		ours := p + ".ours"
		_, err = v.Names.WriteFile(ours, data, &a, false)
		require.NoError(t, err)
		require.NoError(t, v.Names.SetSubsysManager(ours, UIDLoginSubsys))
		mine, myACL := aclOf(t, v, ours)
		require.Equal(t, theirs.Header.Rights, mine.Header.Rights, p)

		tp, err := v.Files.ReadData(theirACL)
		require.NoError(t, err)
		mp, err := v.Files.ReadData(myACL)
		require.NoError(t, err)
		require.Equal(t, tp, mp, p+": ACL page")

		tb, mb := theirACL.Bytes(), myACL.Bytes()
		mask := func(b []byte) []byte {
			b = append([]byte(nil), b...)
			for _, rg := range [][2]int{{0x04, 0x0C}, {0x1C, 0x44}, {0x90, len(b)}} { // UID; times, directory; file map
				for i := rg[0]; i < rg[1]; i++ {
					b[i] = 0
				}
			}
			return b
		}
		require.Equal(t, mask(tb), mask(mb), p+": ACL object's VTOCE")
		require.Equal(t, theirs.Header.ObjectUID, theirACL.Header.DirectoryUID)
		require.Equal(t, mine.Header.ObjectUID, myACL.Header.DirectoryUID)
	}
	r2, err := v.Check()
	require.NoError(t, err)
	require.Equal(t, 12, r2.ACLs)
	// the image was taken from a running system: its free counts are off,
	// some blocks files hold are marked free, and a new file may be given
	// one.  Only those kinds of problem, with new numbers, may appear.
	digits := regexp.MustCompile(`[0-9]+`)
	kinds := map[string]bool{}
	var taken []string
	for _, p := range r.Problems {
		kinds[digits.ReplaceAllString(p, "N")] = true
		var d int
		var who string
		if n, _ := fmt.Sscanf(p, "block %d %s", &d, &who); n == 2 && strings.HasSuffix(p, "is marked free") {
			taken = append(taken, fmt.Sprintf("block %d ", d))
		}
	}
	for _, p := range r2.Problems {
		ok := kinds[digits.ReplaceAllString(p, "N")]
		for _, d := range taken {
			ok = ok || strings.Contains(p, d)
		}
		require.True(t, ok, "new problem: %s", p)
	}
}
