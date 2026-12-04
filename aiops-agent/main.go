// Command aiops-agent is the AI service HA support agent prototype: it
// diagnoses HA group states in layers — rules, correlation, AI inference — and
// recommends an action, without carrying any out.
package main

import "github.com/cloud-barista/ai-ha/aiops-agent/cmd"

func main() {
	cmd.Execute()
}
