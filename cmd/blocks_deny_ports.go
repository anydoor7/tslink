package cmd

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/anydoor7/tslink/internal/callerpolicy"
	"github.com/anydoor7/tslink/internal/mcpaudit"
	"github.com/anydoor7/tslink/internal/output"
	"github.com/anydoor7/tslink/internal/registry"
	"github.com/spf13/cobra"
)

// DenyPortsResult is policy.upstream_deny_ports after a read or a write.
type DenyPortsResult struct {
	Ports         []int  `json:"upstream_deny_ports"`
	Changed       bool   `json:"changed"`
	Revision      uint64 `json:"revision,omitempty"`
	DaemonRunning bool   `json:"daemon_running"`
	Applied       bool   `json:"applied"`
	Message       string `json:"message,omitempty"`
	AuditWarning  string `json:"audit_warning,omitempty"`
}

func storedDenyPorts(regPath string) ([]int, error) {
	reg, _, err := registry.LoadForRuntime(regPath)
	if err != nil {
		return nil, err
	}
	if reg.Policy == nil {
		return []int{}, nil
	}
	return slices.Clone(reg.Policy.UpstreamDenyPorts), nil
}

// setDenyPorts replaces policy.upstream_deny_ports. Adding ports narrows and
// is never held back by the audit journal; removing any port widens, so its
// intent is journaled first and the write refused without it, as for unblock.
// A registered target on a port in the new list refuses the write.
func setDenyPorts(ctx context.Context, regPath string, ports []int) (DenyPortsResult, error) {
	current, err := storedDenyPorts(regPath)
	if err != nil {
		return DenyPortsResult{}, err
	}
	widens := slices.ContainsFunc(current, func(p int) bool { return !slices.Contains(ports, p) })
	audit := mcpaudit.Change{Action: "upstream_deny_ports", Subject: portList(ports)}
	if widens {
		if err := mcpaudit.RecordIntent(ctx, regPath, mcpaudit.Surface(ctx), blockActor(ctx), blocksNowFn(), audit); err != nil {
			return DenyPortsResult{}, err
		}
	}
	var change registry.PolicyChange
	outcome, err := withCapabilityGate([]string{callerpolicy.CapabilityUpstreamDeny}, func() error {
		var werr error
		change, werr = registry.SetUpstreamDenyPorts(ctx, regPath, ports, nil)
		return werr
	})
	if err != nil {
		return DenyPortsResult{}, err
	}
	result := DenyPortsResult{Changed: change.Changed, Revision: change.Revision, DaemonRunning: !outcome.DaemonNotRunning}
	if result.Ports, err = storedDenyPorts(regPath); err != nil {
		return result, err
	}
	if !change.Changed {
		result.Message = "Nothing changed; the stored deny list already matched."
		return result, nil
	}
	if auditErr := mcpaudit.RecordChange(ctx, regPath, mcpaudit.Surface(ctx), blockActor(ctx), blocksNowFn(), audit); auditErr != nil {
		result.AuditWarning = auditErr.Error()
	}
	result.Applied, result.Message, err = confirmSavedPolicy(change.Revision, "", result.DaemonRunning)
	return result, err
}

func portList(ports []int) string {
	parts := make([]string, len(ports))
	for i, p := range ports {
		parts[i] = strconv.Itoa(p)
	}
	return strings.Join(parts, ",")
}

func denyPortsCommand() *cobra.Command {
	command := &cobra.Command{
		Use:   "deny-ports [<port>...]",
		Short: "Show or replace the upstream ports TSLink never dials",
		Long: "With no arguments, show policy.upstream_deny_ports. With ports, replace the list; --clear empties it. " +
			"No proxy, TCP, remote or health-probe dial reaches a listed port, and adding one closes live connections to it. " +
			"A registered target on a listed port refuses the write: change the target first. Owner CLI only.",
		RunE: func(cmd *cobra.Command, args []string) error {
			regPath, err := registryPathFn()
			if err != nil {
				return err
			}
			clear, _ := cmd.Flags().GetBool("clear")
			if clear && len(args) > 0 {
				return output.ErrUsage("--clear takes no ports")
			}
			var result DenyPortsResult
			if !clear && len(args) == 0 {
				result.Ports, err = storedDenyPorts(regPath)
			} else {
				ports := make([]int, 0, len(args))
				for _, a := range args {
					p, perr := strconv.Atoi(a)
					if perr != nil || p < 1 || p > 65535 {
						return output.ErrUsage(fmt.Sprintf("%q is not a port (1..65535)", a))
					}
					ports = append(ports, p)
				}
				result, err = setDenyPorts(cmd.Context(), regPath, ports)
			}
			if jsonOutput(cmd) {
				output.Success("blocks deny-ports", result)
			} else {
				out := cmd.OutOrStdout()
				if len(result.Ports) == 0 {
					fmt.Fprintln(out, "No upstream ports are denied.")
				} else {
					fmt.Fprintf(out, "Denied upstream ports: %s\n", portList(result.Ports))
				}
				if result.AuditWarning != "" {
					fmt.Fprintf(out, "Audit warning: %s\n", result.AuditWarning)
				}
				if result.Message != "" {
					fmt.Fprintln(out, result.Message)
				}
			}
			return err
		},
	}
	command.Flags().Bool("clear", false, "Remove every denied port")
	return command
}
