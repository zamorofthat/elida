package session

import (
	"cmp"
	"slices"
)

// A2AOperationView separates a local decision from the last confirmed
// observation. The catalog profile cannot authenticate a remote cancel.
type A2AOperationView struct {
	OperationRef     string         `json:"operation_ref"`
	NodeID           NodeID         `json:"node_id"`
	BranchClosed     bool           `json:"branch_closed"`
	Authorization    string         `json:"authorization"`
	Dispatch         string         `json:"dispatch"`
	Transport        string         `json:"transport"`
	Receipt          string         `json:"receipt"`
	DeliveryWithheld bool           `json:"delivery_withheld,omitempty"`
	CancelRequest    string         `json:"cancel_request"`
	Evidence         string         `json:"evidence"`
	Task             *A2ATaskStatus `json:"task,omitempty"`
}

// A2AOperationRef correlates a trusted operation with redacted output.
// The original operation ID includes the job ID.
func A2AOperationRef(id string) string {
	return digest([]byte("a2a-operation\x00" + id))
}

func (j *agentJob) a2aOperations() []A2AOperationView {
	views := make([]A2AOperationView, 0, len(j.operations))
	for id, op := range j.operations {
		v := A2AOperationView{
			OperationRef: A2AOperationRef(id), NodeID: op.node.nodeID, BranchClosed: op.node.closed,
			Authorization: op.state, Receipt: "unknown", Evidence: "missing", CancelRequest: "unsupported",
		}
		v.Dispatch = "unclaimed"
		v.Transport = "missing"
		if g := op.a2a; g != nil && g.dispatchClaimed {
			v.Dispatch = "claimed"
			if g.disconnected != nil {
				v.Dispatch = "released"
				if g.transportPending != nil {
					v.Transport = "unconfirmed"
				} else if g.transport != "" {
					v.Transport = g.transport
				}
			}
		}
		switch op.state {
		case "committing":
			v.Authorization = "pending"
		case "succeeded", "failed":
			v.Authorization = "authorized"
			v.Receipt = op.state
			v.DeliveryWithheld = op.withheld
			v.Evidence = "recorded"
		}
		if task := op.task; task != nil {
			if task.committed.Number != 0 {
				snapshot := task.committed
				v.Task = &snapshot
				v.Evidence = "recorded"
			}
			if task.pending != nil {
				v.Evidence = "unconfirmed"
			}
		} else if op.writing != nil || op.a2a != nil && op.a2a.receiptUnconfirmed {
			v.Evidence = "unconfirmed"
		}
		views = append(views, v)
	}
	slices.SortFunc(views, func(a, b A2AOperationView) int { return cmp.Compare(a.OperationRef, b.OperationRef) })
	return views
}
