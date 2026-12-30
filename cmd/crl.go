package cmd

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/project-phoebus/apollofs/pkg/managers"
	"github.com/project-phoebus/apollofs/pkg/uid"
)

var crlReplace bool

func init() {
	rootCmd.AddCommand(crlCommand)
	rootCmd.AddCommand(rmCommand)
	rootCmd.AddCommand(lnCommand)
	rootCmd.AddCommand(subsysMgrCommand)
	crlCommand.Flags().BoolVarP(&crlReplace, "replace", "r", false, "replace an existing link")
}

var crlCommand = &cobra.Command{
	Use:   "crl path text",
	Short: "Create a soft link (like /com/crl): path names the link, text is what it resolves to",
	Args:  cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		v, err := managers.Open(diskImage, true)
		if err != nil {
			return err
		}
		if err := v.Names.CreateLink(args[0], args[1], crlReplace); err != nil {
			v.Close()
			return err
		}
		return v.Close()
	},
}

var rmCommand = &cobra.Command{
	Use:   "rm path",
	Short: "Delete a file, a link or an empty directory",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		v, err := managers.Open(diskImage, true)
		if err != nil {
			return err
		}
		if err := v.Names.Remove(args[0]); err != nil {
			v.Close()
			return err
		}
		return v.Close()
	},
}

var lnCommand = &cobra.Command{
	Use:   "ln existing new",
	Short: "Give a file a second name (a hard link): same UID, its reference count one up",
	Args:  cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		v, err := managers.Open(diskImage, true)
		if err != nil {
			return err
		}
		if err := v.Names.Link(args[0], args[1]); err != nil {
			v.Close()
			return err
		}
		return v.Close()
	},
}

var subsysMgrCommand = &cobra.Command{
	Use:   "subsys-mgr path [subsystem]",
	Short: "Make a file a manager of a protected subsystem (like /com/subs path subsystem -mgr): an ACL object at VTOCE 0x88, and w out of its rights",
	Long: `Make a file a manager of a protected subsystem, as Apollo's installer marks
/com/login, /sys/subsys/login, /sys/spm/spmlogin and /sys/siologin/siologin.

The file gets an unnamed ACL object (sub type 3, one page) whose page names
the subsystem, and its UID goes at the file's VTOCE 0x88.  As the kernel does,
w comes out of the file's owner, group, org and world rights.  A file that
holds an ACL object already keeps it, with the subsystem written into its page.

subsystem is "login" (acl_$login_uid, the default), a UID as apollofs prints
it (0000.0541 is login), or one hex number for a UID whose other word is 0.`,
	Args: cobra.RangeArgs(1, 2),
	RunE: func(cmd *cobra.Command, args []string) error {
		subsys := managers.UIDLoginSubsys
		if len(args) == 2 && args[1] != "login" {
			u, err := parsePrintedUID(args[1])
			if err != nil {
				return fmt.Errorf("subsystem %q: %w", args[1], err)
			}
			subsys = u
		}
		v, err := managers.Open(diskImage, true)
		if err != nil {
			return err
		}
		if err := v.Names.SetSubsysManager(args[0], subsys); err != nil {
			v.Close()
			return err
		}
		return v.Close()
	},
}

// parsePrintedUID reads a UID in the form uid.UID.String prints (the
// second word first), or one hex number for {Hi: n}.
func parsePrintedUID(s string) (uid.UID, error) {
	var u uid.UID
	if strings.Contains(s, ".") {
		if n, err := fmt.Sscanf(s, "%x.%x", &u.Lo, &u.Hi); err != nil || n != 2 {
			return u, fmt.Errorf("not a UID")
		}
		return u, nil
	}
	if _, err := fmt.Sscanf(s, "%x", &u.Hi); err != nil {
		return u, fmt.Errorf("not a UID")
	}
	return u, nil
}
