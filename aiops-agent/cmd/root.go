// Package cmd implements the aiops-agent command-line interface.
package cmd

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/cloud-barista/ai-ha/pkg/aiops/config"
	"github.com/cloud-barista/ai-ha/pkg/logging"
	"github.com/rs/zerolog/log"
	"github.com/spf13/cobra"
)

var (
	flagLogLevel string
	cfg          *config.Config
)

// llmFlags are the command-line flags that take the place of an AIOPS_LLM_*
// variable for one run.
var llmFlags = []struct {
	name, env, usage string
	value            string
}{
	{name: "llm-base-url", env: "AIOPS_LLM_BASE_URL", usage: "OpenAI-compatible API root, such as http://host:8000/v1"},
	{name: "llm-model", env: "AIOPS_LLM_MODEL", usage: "model ID as the server lists it"},
	{name: "llm-output", env: "AIOPS_LLM_OUTPUT", usage: "structured output: json_schema, json_object or none"},
	{name: "llm-timeout", env: "AIOPS_LLM_TIMEOUT", usage: "how long one inference may take, such as 30s"},
}

// rootCmd is the base command.
var rootCmd = &cobra.Command{
	Use:   "aiops-agent",
	Short: "AI service HA support agent (prototype)",
	Long: `aiops-agent diagnoses the state of an AI service HA group in layers: rules,
then correlation, then AI inference, stopping at the first layer that confirms
the fault. It recommends an action and carries none out.

Configuration comes from AIOPS_* environment variables; see
conf/template-aiops.env. Without AIOPS_LLM_BASE_URL the AI inference layer is
off and the other layers still run.`,
	SilenceUsage:  true,
	SilenceErrors: true,
	PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
		overrides := map[string]string{}
		for _, f := range llmFlags {
			if cmd.Flags().Changed(f.name) {
				overrides[f.env] = f.value
			}
		}
		loaded, err := config.Load(overrides)
		if err != nil {
			return err
		}
		cfg = loaded
		if flagLogLevel != "" {
			cfg.LogLevel = flagLogLevel
		}
		logging.Setup(cfg.LogLevel)
		return nil
	},
}

// Execute runs the root command. It is the CLI entry point.
func Execute() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := rootCmd.ExecuteContext(ctx); err != nil {
		log.Error().Err(err).Msg("Command failed")
		os.Exit(1)
	}
}

func init() {
	rootCmd.PersistentFlags().StringVar(&flagLogLevel, "log-level", "", "log level: debug, info, warn, error")
	for i := range llmFlags {
		f := &llmFlags[i]
		rootCmd.PersistentFlags().StringVar(&f.value, f.name, "", f.usage+" (overrides "+f.env+")")
	}
}
