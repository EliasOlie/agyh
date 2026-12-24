package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/EliasOlie/agyh/internal/limits"
)

func (a *app) limitsCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "limits",
		Short: "Show what is left of each agent's plan limits and when they reset",
		Long: `Asks each installed agent's own CLI (claude, agy) how much of its plan is used.
agyh never reads the agents' credentials, and no model call is made.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			reports := limits.Read(cmd.Context())
			if asJSON {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(reports)
			}
			if len(reports) == 0 {
				return errors.New("no supported agent found (claude, agy)")
			}
			w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
			for _, r := range reports {
				if r.Err != "" {
					fmt.Fprintf(w, "%s\t-\t%s\n", r.Agent, r.Err)
				}
				for _, l := range r.Windows {
					reset := l.ResetText
					if !l.ResetsAt.IsZero() {
						reset = l.ResetsAt.In(time.Local).Format("2006-01-02 15:04")
					}
					if reset != "" {
						reset = "resets " + reset
					}
					fmt.Fprintf(w, "%s\t%d%% left\t%s\t%s\n", r.Agent, 100-l.UsedPercent, l.Name, reset)
				}
			}
			return w.Flush()
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}
