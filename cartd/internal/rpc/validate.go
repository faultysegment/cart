package rpc

import (
	"fmt"
	"strings"

	cartv1 "github.com/faultysegment/cart/cartd/gen/proto/go/cart/v1"
)

// ValidateGraphExecutionModes verifies that every executable NODE or MERGE in g
// specifies an explicit ExecutionMode (ISOLATED or UNISOLATED).
func ValidateGraphExecutionModes(g *cartv1.GraphIR) error {
	if g == nil {
		return fmt.Errorf("daemon returned empty graph; refusing to proceed")
	}

	var bad []string
	for _, n := range g.GetNodes() {
		kind := n.GetKind()
		if kind != cartv1.NodeKind_NODE_KIND_NODE && kind != cartv1.NodeKind_NODE_KIND_MERGE {
			continue
		}
		mode := n.GetMode()
		if mode != cartv1.ExecutionMode_EXECUTION_MODE_ISOLATED && mode != cartv1.ExecutionMode_EXECUTION_MODE_UNISOLATED {
			id := n.GetId()
			if id == "" {
				id = "<unnamed>"
			}
			bad = append(bad, id)
		}
	}

	if len(bad) > 0 {
		return fmt.Errorf("graph node(s) [%s] have unspecified execution mode; refusing to proceed (the running cartd daemon may be outdated — restart cartd and retry)", strings.Join(bad, ", "))
	}
	return nil
}
