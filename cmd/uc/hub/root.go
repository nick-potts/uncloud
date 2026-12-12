package hub

import (
	"fmt"

	waypost "github.com/nick-potts/waypost/go"
	"github.com/psviderski/uncloud/internal/cli"
	"github.com/spf13/cobra"
)

func NewRootCommand() *cobra.Command {
	root := &cobra.Command{Use: "hub", Short: "Manage a read-only Waypost participant.", Hidden: true}
	root.AddCommand(
		&cobra.Command{Use: "connect PUBLIC_KEY", Short: "Invite a Hub reader. Give it the returned signed invitation.", Args: cobra.ExactArgs(1), RunE: run},
		&cobra.Command{Use: "disconnect", Short: "Revoke the reader for new connections as machines reconnect.", Args: cobra.NoArgs, RunE: run},
		&cobra.Command{Use: "status", Short: "Show the reader key in the local invitation.", Args: cobra.NoArgs, RunE: run})
	return root
}

func run(cmd *cobra.Command, args []string) error {
	ctx := cmd.Context()
	dir, entry := ctx.Value("cli").(*cli.CLI).Waypost()
	if dir == "" || entry == "" {
		return fmt.Errorf("select a Waypost network")
	}
	var invitation []byte
	var err error
	switch cmd.Name() {
	case "connect":
		invitation, err = waypost.Share(ctx, dir, "hub", args[0])
	case "disconnect":
		_, err = waypost.Remove(ctx, dir, "hub")
	default:
		key, err := waypost.Reader(ctx, dir, "hub")
		if err != nil {
			return err
		}
		if key == "" {
			key = "No Hub reader invited"
		}
		fmt.Println(key)
		return nil
	}
	if err != nil {
		return err
	}
	visit, err := waypost.Visit(ctx, dir, entry)
	if err != nil {
		return fmt.Errorf("updated the invitation locally. Visit a reachable machine to distribute it: %w", err)
	}
	defer visit.Close()
	if invitation != nil {
		fmt.Println(string(invitation))
	}
	return nil
}
