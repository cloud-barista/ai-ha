package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/cloud-barista/ai-ha/pkg/aiops/diag"
	"github.com/cloud-barista/ai-ha/pkg/aiops/llm"
	"github.com/rs/zerolog/log"
	"github.com/spf13/cobra"
)

var (
	flagFormat string
	flagOut    string
	flagNoLLM  bool
	flagHTML   string
)

// record is one scenario's outcome, as --format json prints it and the record
// file keeps it.
type record struct {
	Scenario   string          `json:"scenario"`
	RecordedAt time.Time       `json:"recordedAt"`
	Incident   *diag.Incident  `json:"incident"`
	Diagnosis  *diag.Diagnosis `json:"diagnosis,omitempty"`
	ElapsedMs  float64         `json:"elapsedMs"`
}

var diagnoseCmd = &cobra.Command{
	Use:   "diagnose <scenario.json>...",
	Short: "Diagnose HA group states read from scenario files",
	Long: `Diagnose each scenario file in turn: build the incident and its evidence, then
confirm the fault with the first layer that can, and check the preconditions
of the action it recommends. Nothing is carried out.

A scenario holds an HA group's state as the northbound API answers it; see
aiops-agent/scenarios. A group the framework judged ok with no condition
recorded makes no incident.

An incident the rule and correlation tables leave unconfirmed goes to the
LLM server configured by AIOPS_LLM_* (or the --llm-* flags), once, when its
conditions fall in the AI inference layer's cause scope. The answer is
checked before it is used. Without a server, or with --no-llm, the incident
stays unconfirmed.

Each incident's diagnosis is appended to incidents.jsonl in the output
directory (--out, or AIOPS_OUT_DIR). --format json prints the same records to
standard output, one per line. --html also writes the run as one HTML page,
with nothing to fetch, for a demo.`,
	Args: cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if flagFormat != "text" && flagFormat != "json" {
			return fmt.Errorf("--format must be text or json, not %q", flagFormat)
		}
		dir := cfg.OutDir
		if cmd.Flags().Changed("out") {
			dir = flagOut
		}
		if dir == "" {
			return errors.New("--out must name a directory")
		}

		model, err := aiModel(cmd.Context())
		if err != nil {
			return err
		}
		rec, err := openRecorder(dir)
		if err != nil {
			return err
		}
		// A safety net for the early returns; the success path checks the
		// close below.
		defer rec.f.Close()

		if err := diagnoseAll(cmd.Context(), cmd.OutOrStdout(), rec, model, args); err != nil {
			return err
		}
		if err := rec.close(); err != nil {
			return err
		}
		log.Info().Str("path", rec.path).Int("records", rec.n).Msg("Recorded diagnoses")
		return nil
	},
}

// aiModel returns the model the AI inference layer calls: none when no
// server is configured or --no-llm turns it off for the run.
func aiModel(ctx context.Context) (diag.Completer, error) {
	if flagNoLLM || !cfg.LLM.Enabled() {
		return nil, nil
	}
	c, err := llm.New(cfg.LLM)
	if err != nil {
		return nil, err
	}
	warnIfExternal(ctx, c)
	return c, nil
}

// warnIfExternal warns, once a run, when the diagnosis context may leave the
// network.
func warnIfExternal(ctx context.Context, c *llm.Client) {
	local, err := c.Local(ctx)
	switch {
	case err != nil:
		log.Warn().Err(err).Msg("Cannot tell whether the LLM server is in your network; the diagnosis context is sent to it")
	case !local:
		log.Warn().Msg("The LLM server is not on a private or loopback address; the diagnosis context leaves your network")
	}
}

// diagnoseAll diagnoses each scenario, reporting and recording it. A text
// report over several scenarios ends with a summary; --html writes the run as
// a page as well.
func diagnoseAll(ctx context.Context, out io.Writer, rec *recorder, model diag.Completer, paths []string) error {
	items := make([]reportItem, 0, len(paths))
	for i, path := range paths {
		sc, err := diag.LoadScenario(path)
		if err != nil {
			return err
		}
		start := time.Now()
		c, err := diag.NewContext(sc)
		if err != nil {
			return fmt.Errorf("scenario %s: %w", path, err)
		}
		r := record{Scenario: sc.Name}
		if !c.Healthy() {
			d, err := diag.Diagnose(ctx, c, model)
			if err != nil {
				return err
			}
			r.Incident, r.Diagnosis = &c.Incident, &d
		}
		elapsed := time.Since(start)
		r.ElapsedMs = float64(elapsed.Microseconds()) / 1000
		r.RecordedAt = time.Now().UTC()

		ev := log.Debug().Str("scenario", sc.Name).Dur("elapsed", elapsed)
		if r.Diagnosis != nil {
			ev = ev.Str("incidentId", r.Diagnosis.IncidentID).Str("layer", string(r.Diagnosis.Layer))
		}
		ev.Msg("Diagnosed scenario")

		// Only an incident is recorded: a healthy group has nothing to keep.
		if r.Diagnosis != nil {
			if err := rec.write(r); err != nil {
				return err
			}
		}

		items = append(items, reportItem{rec: r, c: c})
		if flagFormat == "json" {
			if err := writeJSON(out, r); err != nil {
				return err
			}
			continue
		}
		if i > 0 {
			fmt.Fprintln(out)
		}
		writeText(out, c, r, elapsed)
	}

	if flagFormat == "text" && len(items) > 1 {
		recs := make([]record, len(items))
		for i, it := range items {
			recs[i] = it.rec
		}
		writeSummary(out, recs)
	}
	if flagHTML != "" {
		name := ""
		if model != nil {
			name = model.Model()
		}
		if err := writeHTML(flagHTML, name, items); err != nil {
			return err
		}
		log.Info().Str("path", flagHTML).Msg("Wrote the HTML report")
	}
	return nil
}

func writeJSON(w io.Writer, rec record) error {
	line, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("failed to encode the diagnosis: %w", err)
	}
	if _, err := fmt.Fprintf(w, "%s\n", line); err != nil {
		return fmt.Errorf("failed to write the diagnosis: %w", err)
	}
	return nil
}

func init() {
	diagnoseCmd.Flags().StringVar(&flagFormat, "format", "text", "output format: text or json")
	diagnoseCmd.Flags().StringVar(&flagOut, "out", "", "directory to record diagnoses in (default AIOPS_OUT_DIR, or out)")
	diagnoseCmd.Flags().BoolVar(&flagNoLLM, "no-llm", false, "leave the AI inference layer off for this run")
	diagnoseCmd.Flags().StringVar(&flagHTML, "html", "", "also write the run as one HTML page to this file")
	rootCmd.AddCommand(diagnoseCmd)
}
