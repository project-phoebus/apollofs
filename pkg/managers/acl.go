package managers

import (
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/project-phoebus/apollofs/pkg/fs"
	"github.com/project-phoebus/apollofs/pkg/uid"
)

// An extended ACL is an unnamed object of sub type 3 whose UID a file
// holds at VTOCE 0x88.  It has one page.  The kernel makes it in
// acl_$set_acl (lib/kslib/acl.pas): sub type 3, type nil, directory UID the
// marked file's, one reference per file that holds it.  When it checks
// rights it reads only the page.
//
// A protected subsystem's manager (/com/login, /sys/subsys/login,
// /sys/spm/spmlogin and /sys/siologin/siologin on an SR10.2 install) has a
// page with no entries:
//
//	0x00  version 5
//	0x02  acl_$file_acl (0x600)
//	0x0C  number of entries (0 here)
//	0x12  the subsystem (acl_$login_uid, 0x541)
//	0x1A  0x600
//	0x34  entries of 0x20 bytes: person, group and org UIDs, rights
//	0x3F8 FEDCA983
//
// That is the form on Apollo's dn3500_sr10.2 and dn300_sr10.3 volumes.
// With a manager set, the kernel (acl_$make) takes w out of the file's
// four rights bytes.

const (
	aclSubType     = 3
	aclVersion     = 5
	aclPageMagic   = 0xFEDCA983
	aclTypeOff     = 0x02
	aclSubsysOff   = 0x12
	aclType2Off    = 0x1A
	aclMagicOff    = 0x3F8
	aclVTOCEFlags  = 0x9800 // in use, as on every ACL object Apollo made
	rightsWriteBit = 0x02   // w in an owner, group, org or world rights byte
)

var (
	// UIDFileACL is acl_$file_acl.
	UIDFileACL = uid.UID{Hi: 0x600}
	// UIDLoginSubsys is acl_$login_uid, the protected subsystem login.
	UIDLoginSubsys = uid.UID{Hi: 0x541}

	// ErrNotManaged is returned for an object that cannot carry a mark.
	ErrNotManaged = errors.New("not a file")
)

// subsysPage is the ACL page of a manager of subsys.
func subsysPage(subsys uid.UID) []byte {
	p := make([]byte, pageBytes)
	binary.BigEndian.PutUint16(p[0:], aclVersion)
	putUID(p[aclTypeOff:], UIDFileACL)
	putUID(p[aclSubsysOff:], subsys)
	putUID(p[aclType2Off:], UIDFileACL)
	binary.BigEndian.PutUint32(p[aclMagicOff:], aclPageMagic)
	return p
}

func putUID(b []byte, u uid.UID) {
	binary.BigEndian.PutUint32(b[0:], u.Hi)
	binary.BigEndian.PutUint32(b[4:], u.Lo)
}

// newACLObject makes an ACL object for the file file with page as its
// page, and returns its UID.  Person, group and org are the SIDs of
// Apollo's installer, which set every mark on its volumes; the kernel does
// not read them.
func (nm *NamingManager) newACLObject(file uid.UID, page []byte, hint fs.DAddr) (uid.UID, error) {
	e := &fs.VTOCE{}
	h := &e.Header
	h.Version = 1
	h.SystemType = aclSubType
	h.Flags = aclVTOCEFlags
	h.ObjectUID = nm.v.NewUID()
	h.ObjectTypeDefUID = uid.Empty
	nm.stampTimes(e)
	h.DirectoryUID = file
	h.ObjectLockKey = 1
	h.OwnerUID = uid.UID{Hi: 0x542}
	h.GroupUID = uid.UID{Hi: 0x800048}
	h.OrgUID = uid.UID{Hi: 0x800080}
	h.Rights = [5]byte{0x10, 0x10, 0x10, 0x0F, 0}
	h.GroupID, h.OrgID = 0x0a, 0x0c
	h.RefCount = 1
	x, err := nm.v.VTOC.AllocateEntry(e, hint)
	if err != nil {
		return uid.Empty, err
	}
	if err := nm.v.Files.WriteData(e, page, aclSubType<<16, x.BlockDAddr()); err != nil {
		return uid.Empty, err
	}
	return h.ObjectUID, nm.v.VTOC.PutEntry(x, e)
}

// fileEntry returns the VTOCE of the file p names.
func (nm *NamingManager) fileEntry(p string) (fs.VTOCX, *fs.VTOCE, error) {
	u, err := nm.Resolve(p)
	if err != nil {
		return 0, nil, err
	}
	x, err := nm.v.VTOC.GetIndexForUID(u)
	if err != nil {
		return 0, nil, err
	}
	e, err := nm.v.VTOC.GetEntry(x)
	if err != nil {
		return 0, nil, err
	}
	if e.IsDirectory() {
		return 0, nil, fmt.Errorf("%s: %w", p, ErrNotManaged)
	}
	return x, e, nil
}

// ACLPage returns the page of the ACL object e holds, or nil if it has none.
func (nm *NamingManager) ACLPage(e *fs.VTOCE) ([]byte, error) {
	if e.Header.ObjectACLUID == uid.Empty {
		return nil, nil
	}
	ae, err := nm.v.VTOC.GetEntryForUID(e.Header.ObjectACLUID)
	if err != nil {
		return nil, fmt.Errorf("ACL object %v: %w", e.Header.ObjectACLUID, err)
	}
	return nm.v.Files.ReadData(ae)
}

// SetSubsysManager makes the file p a manager of the protected subsystem
// subsys, as /com/subs FILE SUBSYS -mgr does: its ACL object's page names
// subsys, and its rights lose w.  A file that has an ACL object already
// keeps it, with the subsystem written into its page.
func (nm *NamingManager) SetSubsysManager(p string, subsys uid.UID) error {
	x, e, err := nm.fileEntry(p)
	if err != nil {
		return err
	}
	if a := e.Header.ObjectACLUID; a != uid.Empty {
		ax, err := nm.v.VTOC.GetIndexForUID(a)
		if err != nil {
			return fmt.Errorf("%s: ACL object %v: %w", p, a, err)
		}
		ae, err := nm.v.VTOC.GetEntry(ax)
		if err != nil {
			return err
		}
		page, err := nm.v.Files.ReadData(ae)
		if err != nil {
			return err
		}
		if len(page) < pageBytes {
			page = append(page, make([]byte, pageBytes-len(page))...)
		}
		putUID(page[aclSubsysOff:], subsys)
		if err := nm.v.Files.WriteData(ae, page[:pageBytes], aclSubType<<16, ax.BlockDAddr()); err != nil {
			return err
		}
		if err := nm.v.VTOC.PutEntry(ax, ae); err != nil {
			return err
		}
	} else {
		a, err := nm.newACLObject(e.Header.ObjectUID, subsysPage(subsys), x.BlockDAddr())
		if err != nil {
			return err
		}
		e.Header.ObjectACLUID = a
	}
	for i := 0; i < 4; i++ {
		e.Header.Rights[i] &^= rightsWriteBit
	}
	return nm.v.VTOC.PutEntry(x, e)
}

// CopyACL gives the file p an ACL object of its own with the page of
// like's, as a file made --like it should have.  It does nothing when like
// has none or p has one already.
func (nm *NamingManager) CopyACL(p, like string) error {
	_, le, err := nm.fileEntry(like)
	if err != nil {
		return err
	}
	page, err := nm.ACLPage(le)
	if err != nil || page == nil {
		return err
	}
	x, e, err := nm.fileEntry(p)
	if err != nil || e.Header.ObjectACLUID != uid.Empty {
		return err
	}
	a, err := nm.newACLObject(e.Header.ObjectUID, page, x.BlockDAddr())
	if err != nil {
		return err
	}
	e.Header.ObjectACLUID = a
	return nm.v.VTOC.PutEntry(x, e)
}

// releaseACL drops e's reference to its ACL object, freeing the object
// with its last reference.  e itself is not stored.
func (nm *NamingManager) releaseACL(e *fs.VTOCE) error {
	a := e.Header.ObjectACLUID
	if a == uid.Empty {
		return nil
	}
	ax, err := nm.v.VTOC.GetIndexForUID(a)
	if err != nil {
		// a dangling mark: nothing to free
		return nil
	}
	ae, err := nm.v.VTOC.GetEntry(ax)
	if err != nil {
		return err
	}
	if ae.Header.SystemType != aclSubType {
		return fmt.Errorf("ACL object %v has sub type %d", a, ae.Header.SystemType)
	}
	if ae.Header.RefCount > 1 {
		ae.Header.RefCount--
		return nm.v.VTOC.PutEntry(ax, ae)
	}
	if err := nm.v.Files.FreeData(ae); err != nil {
		return err
	}
	return nm.v.VTOC.FreeEntry(a)
}
