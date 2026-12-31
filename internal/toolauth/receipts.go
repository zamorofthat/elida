package toolauth

import (
	"context"

	"elida/internal/session"
)

type DraftHistory interface {
	DraftStatus(context.Context, string, string) (Receipt, error)
	RecordDraft(context.Context, string, Receipt, uint64) error
}

// A successful read can be withheld from the worker. A failed read has no result to withhold.
func (r Receipt) ValidRead() bool {
	return ValidOperationID(r.OperationID) && r.RecordRef == "" && (r.Outcome == "succeeded" || (r.Outcome == "failed" && !r.DeliveryWithheld))
}

func (r Receipt) ValidDraft() bool {
	if r.DeliveryWithheld || !ValidOperationID(r.OperationID) {
		return false
	}
	switch r.Outcome {
	case "succeeded":
		return opaque.MatchString(r.RecordRef)
	case "failed", "canceled":
		return r.RecordRef == ""
	}
	return false
}

func (s *Service) Record(ctx context.Context, p session.RunnerPrincipal, receipt Receipt) error {
	id := receipt.OperationID
	if receipt.ValidRead() {
		if _, ok := s.Runs.ToolState(p, id); ok {
			return s.Runs.RecordRead(p, id, session.ToolResult{Outcome: receipt.Outcome, DeliveryWithheld: receipt.DeliveryWithheld})
		}
	}
	if !receipt.ValidDraft() || s.Drafts == nil || s.Clients[p.Runner] == "" {
		return session.ErrToolDenied
	}
	scope := session.RunnerScope(p.Runner, s.Clients[p.Runner])
	seq, err := s.Runs.DraftSequence(p, id, scope)
	if err != nil {
		return err
	}
	return s.Drafts.RecordDraft(ctx, scope, receipt, seq)
}

func (s *Service) Lookup(ctx context.Context, p session.RunnerPrincipal, id string) (Receipt, error) {
	if !ValidOperationID(id) {
		return Receipt{}, session.ErrToolDenied
	}
	if state, ok := s.Runs.ToolState(p, id); ok {
		return Receipt{OperationID: id, Outcome: state.Outcome, DeliveryWithheld: state.DeliveryWithheld}, nil
	}
	if s.Drafts == nil || s.Clients[p.Runner] == "" {
		return Receipt{}, session.ErrToolDenied
	}
	return s.Drafts.DraftStatus(ctx, session.RunnerScope(p.Runner, s.Clients[p.Runner]), id)
}
