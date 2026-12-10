package commands

import "github.com/spf13/cobra"

// internalCmd groups the hidden commands af runs for itself rather than a
// person (#5571 W7.8): git runs `af internal git-credential` as the repo-local
// credential helper a provisioned sandbox workspace's config names, and the gh
// shim first on that workspace's PATH runs `af internal gh-shim`.
var internalCmd = &cobra.Command{
	Use:    "internal",
	Short:  "Commands af runs for itself",
	Hidden: true,
}

func init() {
	rootCmd.AddCommand(internalCmd)
}
