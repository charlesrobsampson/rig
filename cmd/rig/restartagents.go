package main

import (
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/charlesrobsampson/rig/internal/api"
)

func newRestartAgentsCmd(a *app) *cobra.Command {
	var all bool
	var service string
	cmd := &cobra.Command{
		Use:   "restart-agents [--all] [--service <name>] [ticket]",
		Short: "Relaunch agents that were lost (Docker or the daemon restarted)",
		Long: `Relaunch the agents rig found lost: their container exited or their terminal went
away while their ticket was in use and nobody stopped it. Each agent resumes its session
and is told, in one line, that its terminal was lost and to read its plan, tasks and
git status and carry on (an agent that was mid-turn is also told to check git status for
uncommitted work first). A stopped or done ticket is never relaunched.

The setting defaults.policy.restart_agents (off, ask, auto; default ask) decides whether
rig does this by itself; with ask it lists the lost agents as drift and waits for this.`,
		Args: usageArgs(cobra.MaximumNArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			p := api.AgentRestartParams{All: all, Service: service}
			if len(args) == 1 {
				p.Ticket = args[0]
			}
			if all == (p.Ticket != "") {
				return usageError(errors.New("give a ticket, or --all"))
			}
			c, err := a.connect(cmd.Context(), true)
			if err != nil {
				return err
			}
			defer c.Close()
			var res api.AgentRestartResult
			if err := c.Call(cmd.Context(), api.MethodAgentRestart, p, &res); err != nil {
				return err
			}
			if a.json {
				return printJSON(cmd.OutOrStdout(), res)
			}
			if len(res.Agents) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "no lost agents")
			}
			failed := false
			for _, r := range res.Agents {
				switch {
				case r.Error != "":
					failed = true
					fmt.Fprintf(cmd.ErrOrStderr(), "%s/%s: not relaunched: %s\n", r.Ticket, r.Service, r.Error)
				case r.Resumed:
					fmt.Fprintf(cmd.OutOrStdout(), "%s/%s: relaunched, session resumed\n", r.Ticket, r.Service)
				default:
					fmt.Fprintf(cmd.OutOrStdout(), "%s/%s: relaunched fresh (no earlier session found)\n", r.Ticket, r.Service)
				}
			}
			if failed {
				return exitError{code: 1}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "relaunch the lost agents of every ticket")
	cmd.Flags().StringVar(&service, "service", "", "only this service's agent")
	return cmd
}
