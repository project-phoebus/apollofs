package cmd

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/project-phoebus/apollofs/pkg/managers"
)

func Check(diskImage string) error {
	v, err := managers.Open(diskImage, false)
	if err != nil {
		return err
	}
	defer v.Close()
	r, err := v.Check()
	if err != nil {
		return err
	}
	for _, p := range r.Problems {
		fmt.Println(p)
	}
	l := v.LV.Label.BATHeader
	fmt.Printf("%d objects (%d directories), %d links, %d blocks in use, %d of %d free\n",
		r.Objects, r.Dirs, r.Links, r.BlocksInUse, l.NumFreeBlocks, l.NumBlocksRepresented)
	if r.ExtraNames > 0 {
		fmt.Printf("%d extra names of objects with more than one\n", r.ExtraNames)
	}
	if r.ACLs > 0 {
		fmt.Printf("%d extended ACL objects (unnamed, held at VTOCE 0x88)\n", r.ACLs)
	}
	if r.ReservedPages > 0 {
		fmt.Printf("note: %d pages reserved but never written (the kernel stopped first); they read as zeros\n", r.ReservedPages)
	}
	if r.UncountedNames > 0 {
		fmt.Printf("note: %d objects have RefCount 0 for their one name (written before apollofs counted names; ln takes 0 as 1)\n", r.UncountedNames)
	}
	if len(r.Problems) > 0 {
		return fmt.Errorf("%d problems", len(r.Problems))
	}
	return nil
}

func init() {
	rootCmd.AddCommand(checkCommand)
}

var checkCommand = &cobra.Command{
	Use:     "check",
	Aliases: []string{"salvol"},
	Short:   "Check the volume's VTOC, file maps, directories and BAT for consistency (read-only)",
	Args:    cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		return Check(diskImage)
	},
}
