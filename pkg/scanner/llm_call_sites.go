package scanner

import (
	"github.com/infracost/cli/pkg/logging"
	projecttype "github.com/infracost/go-proto/pkg/project"
	gotree "github.com/infracost/go-proto/pkg/tree"
	"github.com/infracost/go-proto/pkg/tree/ai/code"
	treepb "github.com/infracost/proto/gen/go/infracost/tree"
)

// callSitesFromProto reads the call sites from a tree. Tests replace it to
// make the read fail.
var callSitesFromProto = gotree.CallSitesFromProto

// setLLMCallSites reads the LLM call sites in a project's tree into result,
// and sets LLMCallSitesRead when it could. A tree the call sites can't be read
// from leaves them out; the scan carries on.
func setLLMCallSites(result *ProjectResult, projectType projecttype.Type, tree *treepb.Tree) {
	sites, err := llmCallSites(projectType, tree)
	if err != nil {
		logging.Warnf("failed to read LLM call sites for %q: %s", result.Name, err)
		return
	}
	result.LLMCallSites = sites
	result.LLMCallSitesRead = true
}

// llmCallSites returns the LLM call sites in an appcode project's tree. Other
// project types have none.
func llmCallSites(projectType projecttype.Type, tree *treepb.Tree) ([]code.CallSite, error) {
	if projectType != projecttype.AppCode || tree == nil {
		return nil, nil
	}
	return callSitesFromProto(tree)
}
