package cmd

import (
	"context"
	"errors"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/anydoor7/tslink/internal/accesslog"
	"github.com/anydoor7/tslink/internal/config"
	"github.com/anydoor7/tslink/internal/output"
	"github.com/spf13/cobra"
)

// runAccessLogFollow tails the local access log until interrupted. With
// --json each record is one envelope line whose data is an event or a gap.
func runAccessLogFollow(cmd *cobra.Command, a accessLogArguments) error {
	for _, name := range []string{"since", "until", "limit"} {
		if cmd.Flags().Changed(name) {
			return output.ErrUsage("--follow does not accept --" + name)
		}
	}
	dir, err := config.Dir()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return followAccessLogAt(ctx, dir, a, jsonOutput(cmd), cmd.OutOrStdout())
}

func followAccessLogAt(ctx context.Context, dir string, a accessLogArguments, asJSON bool, out io.Writer) error {
	if a.AfterEventID != "" {
		if err := accesslog.ValidateEventID(a.AfterEventID); err != nil {
			return output.ErrUsage("after: " + err.Error())
		}
	}
	opts := accesslog.FollowOptions{Filter: accesslog.Filter{AllowedApps: a.allowedApps, App: a.App, Who: a.Who, Decision: a.Decision}, AfterEventID: a.AfterEventID}
	err := accesslog.Follow(ctx, dir, opts, func(item accesslog.FollowItem) error {
		switch {
		case asJSON:
			output.WriteJSON(out, output.NewSuccess("access log", item))
		case item.Event != nil:
			formatAccessEvent(*item.Event, out)
		default:
			formatAccessGap(item.Gap, out)
		}
		return nil
	})
	if errors.Is(err, context.Canceled) && ctx.Err() != nil {
		return nil // interrupted: the normal end of a tail
	}
	return err
}
