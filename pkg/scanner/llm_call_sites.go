package scanner

import (
	projecttype "github.com/infracost/go-proto/pkg/project"
	gotree "github.com/infracost/go-proto/pkg/tree"
	"github.com/infracost/go-proto/pkg/tree/ai/code"
	treepb "github.com/infracost/proto/gen/go/infracost/tree"
)

// llmCallSites returns the LLM call sites in an appcode project's tree. Other
// project types have none.
func llmCallSites(projectType projecttype.Type, tree *treepb.Tree) ([]code.CallSite, error) {
	if projectType != projecttype.AppCode || tree == nil {
		return nil, nil
	}
	return gotree.CallSitesFromProto(tree)
}
