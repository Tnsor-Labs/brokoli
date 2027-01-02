package engine

import (
	"errors"
	"fmt"

	actuallyfine "github.com/Tnsor-Labs/actually-fine/adapter/brokoli"
	"github.com/Tnsor-Labs/actually-fine/contract"
	actualfineresult "github.com/Tnsor-Labs/actually-fine/result"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
	"github.com/Tnsor-Labs/brokoli/quality/contractgate"
)

// contractEvidenceSink turns one contract finding into a run log line.
// Shared by the batch and streamed gates so a finding reads identically
// whichever path produced it -- the point of the gate is the evidence,
// and evidence that changed shape with the execution mode would be worse
// than none.
func (r *Runner) contractEvidenceSink(node models.Node) func(actualfineresult.Event) error {
	return func(event actualfineresult.Event) error {
		level := models.LogLevelWarning
		if event.Status == "warning" {
			level = models.LogLevelInfo
		}
		r.log(node.ID, level, "actually-fine %s: rule=%s line=%d action=%s path=%s message=%s",
			event.Status, event.RuleID, event.Line, event.Action, event.Path, event.Message)
		return nil
	}
}

// contractSummaryLine is the one-line outcome both paths log.
func (r *Runner) contractSummaryLine(node models.Node, summary actuallyfine.Summary) {
	r.log(node.ID, models.LogLevelInfo,
		"actually-fine summary: %d records, %d cleared, %d warnings, %d quarantined, %d breached, halted=%t",
		summary.Total, summary.Cleared, summary.Warnings, summary.Quarantined, summary.Breached, summary.Halted)
}

// contractOf returns the contract of a contract_gate node.
func contractOf(node models.Node) (contract.Contract, error) {
	raw, ok := node.Config["contract"]
	if !ok {
		return contract.Contract{}, errors.New("contract_gate node requires contract config")
	}
	c, err := contractgate.DecodeContract(raw)
	if err != nil {
		return contract.Contract{}, fmt.Errorf("decode contract_gate contract: %w", err)
	}
	return c, nil
}

// runContractGate passes on the rows that the contract clears. It changes no
// value, so the columns keep their types.
func (r *Runner) runContractGate(node models.Node, input *common.DataSet, schema columnSchema) (nodeExecutionResult, error) {
	c, err := contractOf(node)
	if err != nil {
		return nodeExecutionResult{}, err
	}
	evidence := r.contractEvidenceSink(node)
	output, summary, err := contractgate.Run(r.ctx, c, input, evidence)
	r.contractSummaryLine(node, summary)
	if err != nil {
		return nodeExecutionResult{}, err
	}
	return nodeExecutionResult{output: output, outputSchema: schema}, nil
}
