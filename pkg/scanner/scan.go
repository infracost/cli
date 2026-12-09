package scanner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/infracost/cli/pkg/logging"
	"github.com/infracost/cli/pkg/plugins"
	repoconfig "github.com/infracost/config"
	"github.com/infracost/go-proto/pkg/address"
	"github.com/infracost/go-proto/pkg/diagnostic"
	goprotoevent "github.com/infracost/go-proto/pkg/event"
	projecttype "github.com/infracost/go-proto/pkg/project"
	providerconv "github.com/infracost/go-proto/pkg/providers"
	"github.com/infracost/go-proto/pkg/rat"
	"github.com/infracost/go-proto/pkg/tree/ai/code"
	treeresource "github.com/infracost/go-proto/pkg/tree/resource"
	parserapi "github.com/infracost/proto/gen/go/infracost/parser/api"
	"github.com/infracost/proto/gen/go/infracost/parser/event"
	"github.com/infracost/proto/gen/go/infracost/parser/options"
	"github.com/infracost/proto/gen/go/infracost/parser/terraform"
	pluginpb "github.com/infracost/proto/gen/go/infracost/plugin"
	"github.com/infracost/proto/gen/go/infracost/provider"
	treepb "github.com/infracost/proto/gen/go/infracost/tree"
	"github.com/infracost/proto/gen/go/infracost/usage"
	"golang.org/x/oauth2"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
)

// PluginOpts holds arbitrary plugin-specific parse options, keyed by plugin
// name then option key (nested when the option key is dotted). The schema of
// the inner map is owned by the plugin that matches the outer key.
type PluginOpts map[string]map[string]any

// RunQuotaExceededError reports that the organization exceeded its monthly run
// limit. Message is the pricing API's text, which names the contact address.
type RunQuotaExceededError struct {
	Message string
}

func (e *RunQuotaExceededError) Error() string {
	return e.Message
}

// runQuotaReason and runQuotaDomain are the ErrorInfo tag a provider plugin
// puts on its run-limit status. gRPC also returns ResourceExhausted when a
// plugin's output exceeds the max message size, so the code alone is not
// enough to tell them apart, and the domain keeps an untagged plugin from
// putting its own text in front of the user as a billing message.
const (
	runQuotaReason = "ABOVE_QUOTA"
	runQuotaDomain = "pricing.api.infracost.io"
)

// wrapProviderError converts a provider plugin failure into a scan error. The
// typed run-quota error does not survive the plugin boundary, so it is
// reconstructed from the gRPC status.
func wrapProviderError(name string, err error) error {
	st, ok := status.FromError(err)
	if ok && st.Code() == codes.ResourceExhausted {
		for _, detail := range st.Details() {
			info, ok := detail.(*errdetails.ErrorInfo)
			if ok && info.GetReason() == runQuotaReason && info.GetDomain() == runQuotaDomain {
				return &RunQuotaExceededError{Message: st.Message()}
			}
		}
	}
	return fmt.Errorf("failed to execute provider %s: %w", name, err)
}

// ErrProjectSkipped is returned by ScanProject for a project it doesn't scan:
// an appcode project without AIEnabled. Callers leave it out of their results.
var ErrProjectSkipped = errors.New("project skipped: app code is only scanned with AI policies enabled")

// projectTypeBicep is the Bicep project type. go-proto has no constant for it yet.
const projectTypeBicep projecttype.Type = "bicep"

// errBicepNotCached skips the parse cache for Bicep. A registry module tag
// can move with no local change, and the CLI can't see which modules a
// parse pulled.
var errBicepNotCached = errors.New("parse cache is off for Bicep projects")

// aiProviderName is the ai provider's name. It and the appcode parser are only
// used when ScanProjectOptions.AIEnabled is set.
const aiProviderName = "infracost/ai"

// AIEnabled reads the enableAiPlugin flag from run parameters' featureFlags.
// Missing or unreadable flags leave it off.
func AIEnabled(featureFlags json.RawMessage) bool {
	flags := new(event.FeatureFlags)
	if len(featureFlags) == 0 || (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(featureFlags, flags) != nil {
		return false
	}
	return flags.GetEnableAiPlugin()
}

// IsAIProvider reports whether a provider plugin is the ai provider, which only
// runs with AIEnabled.
func IsAIProvider(name string) bool { return name == aiProviderName }

// ProjectResult holds the outputs for a single project scan.
type ProjectResult struct {
	Name              string
	Config            *repoconfig.Project
	TotalMonthlyCost  *rat.Rat
	Resources         []*provider.Resource
	FinopsResults     []*provider.FinopsPolicyResult
	TagPolicyResults  []goprotoevent.TaggingPolicyResult
	Diagnostics       []*diagnostic.Diagnostic
	RemoteModuleCalls []string
	// LLMCallSites are the LLM calls in an appcode project's code, from its
	// tree. Other project types have none.
	LLMCallSites []code.CallSite
	// LLMCallSitesRead reports whether LLMCallSites was read from the
	// project's tree. It is false when the project has no tree (it ended with
	// a critical diagnostic) or its call sites couldn't be read, so an empty
	// LLMCallSites doesn't mean the project has no LLM calls. Comparing call
	// sites across commits should skip a project unless both sides are read.
	LLMCallSitesRead bool
}

// ScanProjectOptions contains all the inputs needed to scan a single project.
type ScanProjectOptions struct {
	RootDir    string
	CacheDir   string
	RepoConfig *repoconfig.Config
	Project    *repoconfig.Project

	// TokenSource is consulted immediately before each provider plugin call so
	// long multi-project scans don't reuse an expired access token.
	TokenSource oauth2.TokenSource
	// AccessToken is a fallback for callers that don't have a refresh-capable token source.
	AccessToken string // nolint:gosec // G117: passed to providers, and not exposed
	// PricingAPIKey is a static key for a self-hosted Cloud Pricing API. When
	// set it is sent to providers as the pricing API key instead of the OAuth
	// access token (which a self-hosted pricing API cannot validate), and the
	// TokenSource is never consulted.
	PricingAPIKey   string // nolint:gosec // G117: passed to providers, and not exposed
	BranchName      string
	RepositoryName  string
	OrgID           string
	PricingEndpoint string
	// CostdevEndpoint is cost.dev's API, which AI policies read their model
	// catalog from. Empty uses the public one.
	CostdevEndpoint string
	Currency        string
	TraceID         string
	// AIEnabled is the run parameters' enableAiPlugin feature flag. Without it,
	// appcode projects aren't parsed and the ai provider doesn't run.
	AIEnabled bool

	ProductionFilters         []*event.ProductionFilter
	FinopsPolicies            []*event.FinopsPolicySettings
	TagPolicies               []*event.TagPolicy
	UsageDefaults             *event.UsageDefaults
	RepoUsage                 *usage.Usage
	PreviousResourceAddresses []string

	Plugins       *plugins.Config
	Logging       logging.Config
	PluginOptions PluginOpts
	// FetchAuth carries transport-level auth for remote fetches (the developer's
	// on-disk SSH keys), passed to the plugin's in-process getter.
	FetchAuth *options.FetchAuth
	// PrivateSourceAllowlist lists hosts, IPs and CIDR ranges the parser may fetch
	// modules from even though they are private; its SSRF guard stays on for
	// everything else. Set it only from the caller's own environment, never from
	// repo content, and not for untrusted runs.
	PrivateSourceAllowlist []string
}

// ScanProject scans a single project and returns its resources, costs, and policy results.
func ScanProject(ctx context.Context, opts *ScanProjectOptions) (*ProjectResult, error) {
	absoluteProjectPath := filepath.Clean(filepath.Join(opts.RootDir, opts.Project.Path))

	// Load project-level usage data (overlay on top of repo-level).
	projectUsage := opts.RepoUsage
	if opts.Project.UsageFile != "" && opts.Project.UsageFile != opts.RepoConfig.UsageFilePath {
		usagePath := filepath.Join(opts.RootDir, opts.Project.UsageFile)
		if stat, err := os.Stat(usagePath); err == nil && !stat.IsDir() {
			f, err := os.Open(usagePath) // #nosec G304 -- user-specified usage file in their repo
			if err != nil {
				return nil, fmt.Errorf("failed to open usage file %q: %w", usagePath, err)
			}
			usageDefaults := LoadUsageDefaults(opts.UsageDefaults, opts.Project.Name)
			u, err := LoadUsageData(f, usageDefaults)
			_ = f.Close()
			if err != nil {
				return nil, fmt.Errorf("failed to load usage data from %q: %w", usagePath, err)
			}
			projectUsage = u
		}
	}

	// Evaluate production filters.
	isProduction := EvaluateProductionFilters(opts.ProductionFilters, opts.RepositoryName, opts.BranchName, opts.Project.Name)

	projectType := projecttype.Resolve(opts.Project.Type, absoluteProjectPath)
	if projectType == projecttype.AppCode && !opts.AIEnabled {
		return nil, ErrProjectSkipped
	}
	parserPlugin, err := opts.Plugins.ParserPluginForProject(ctx, string(projectType))
	if err != nil {
		return nil, fmt.Errorf("failed to load parser plugin for project type %q: %w", projectType, err)
	}

	overrides := make(map[string]any)
	if opts.PluginOptions != nil {
		for _, key := range []string{string(projectType), parserPlugin.Info.GetName(), strings.TrimPrefix(parserPlugin.Info.GetName(), "infracost/")} {
			if values, ok := opts.PluginOptions[key]; ok {
				maps.Copy(overrides, values)
			}
		}
	}

	genericOptions := buildGenericOptions(opts)
	// The plugin blob is always forwarded verbatim, keyed by the project type, so every plugin
	// (Terraform, CloudFormation, Kubernetes, ...) receives its persisted parse options - including
	// per-environment options like a Helm chart's selected values files. Overrides are also just
	// always applied.
	rawOptions, err := pluginBlobJSON(opts.Project, string(projectType), overrides)
	if err != nil {
		return nil, fmt.Errorf("failed to build parser plugin options: %w", err)
	}

	// Try the parser-results cache first. The fingerprint folds in the parse options and the
	// project's dependency paths so e.g. a different env, tfvars file or local module edit
	// invalidates correctly. Skipping the gRPC + HCL parse + module load is the entire point of
	// this cache; the typical hot path on a 10k-project repo where one project changed is N-1
	// hits + 1 miss.
	pluginName := parserPlugin.Info.GetName()
	pluginVersion := parserPlugin.Info.GetVersion()

	var fingerprint string
	genericFingerprint, fpErr := genericOptionsFingerprint(genericOptions)
	if fpErr == nil && projectType == projectTypeBicep {
		fpErr = errBicepNotCached
	}
	if fpErr == nil {
		extra := append(append(genericFingerprint, 0), rawOptions...)
		fingerprint, fpErr = fingerprintProject(opts.RootDir, absoluteProjectPath, opts.Project.DependencyPaths, extra)
	}
	if fpErr != nil {
		logging.Debugf("parser cache skipped for %q: %s", absoluteProjectPath, fpErr)
	}

	var response *pluginpb.ParseResponse
	if fpErr == nil {
		response = loadParsedResponse(pluginName, pluginVersion, absoluteProjectPath, fingerprint)
	}

	if response == nil {
		parseStart := time.Now()
		response, err = parserPlugin.Parse(ctx, &pluginpb.ParseRequest{
			Path:           absoluteProjectPath,
			GenericOptions: genericOptions,
			RawOptions:     rawOptions,
			// raw_options_format was removed from the proto - raw_options is always JSON now.
		})
		if err != nil {
			return nil, fmt.Errorf("parser plugin error: %w (run with --debug or set INFRACOST_CLI_LOG_LEVEL=debug for more details)", err)
		}
		// A cancelled parse may hold a partial tree.
		if fpErr == nil && response != nil && ctx.Err() == nil {
			deps, ok := treeDependencies(opts.RootDir, absoluteProjectPath, response.GetTree().GetDependencyPaths(), parseStart, time.Now())
			if ok {
				saveParsedResponse(pluginName, pluginVersion, absoluteProjectPath, fingerprint, deps, response)
			} else {
				logging.Debugf("not caching parser response for %q: a dependency changed during the parse", absoluteProjectPath)
			}
		}
	}

	projectResult := &ProjectResult{
		Name:   opts.Project.Name,
		Config: opts.Project,
	}

	// Extract diagnostics from the parser response.
	if response != nil && response.Diagnostics != nil {
		diags := diagnostic.FromProto(response.Diagnostics)
		projectResult.Diagnostics = diags.Unwrap()
		if diags.Critical().Len() > 0 {
			return projectResult, nil
		}
	}

	if response == nil || response.Tree == nil {
		return nil, fmt.Errorf("parser plugin returned no tree and no critical diagnostics")
	}

	projectResult.RemoteModuleCalls = response.Tree.GetRemoteModuleCalls()
	setLLMCallSites(projectResult, projectType, response.Tree)
	requiredProviders := GetRequiredProvidersFromTree(response.Tree)
	if len(requiredProviders) == 0 && projectType == repoconfig.ProjectTypeCloudFormation {
		requiredProviders = []provider.Provider{provider.Provider_PROVIDER_AWS}
	}

	// nil FinopsPolicies => leave the config nil so the provider evaluates all
	// policies; an empty (non-nil) slice keeps the config so it evaluates none.
	var finopsPolicyConfig *provider.FinopsPolicyConfiguration
	if opts.FinopsPolicies != nil {
		finopsPolicyConfig = &provider.FinopsPolicyConfiguration{
			Policies: opts.FinopsPolicies,
		}
	}

	input := &provider.TreeInput{
		Tree:         response.Tree,
		AbsolutePath: absoluteProjectPath,
		ProjectInfo: &provider.ProjectInfo{
			Name:         opts.Project.Name,
			BranchName:   opts.BranchName,
			Workspace:    opts.Project.Terraform.Workspace,
			IsProduction: isProduction,
			// The resolved type, not the configured one, so an untyped project
			// reports what it was actually parsed as.
			Type: string(projectType),
		},
		PreviousResourceAddresses: opts.PreviousResourceAddresses,
		Usage:                     projectUsage,
		FinopsPolicyConfig:        finopsPolicyConfig,
		Features: &provider.Features{
			EnablePriceLookups:         true,
			EnableRecommendations:      true,
			EnableFinopsPolicies:       true,
			EnableEnvironmentalMetrics: true,
		},
		Settings: &provider.Settings{
			Currency:      opts.Currency,
			UseDiskCaches: true,
		},
		Infracost: &provider.Infracost{
			ApiKey:             opts.AccessToken,
			PricingApiEndpoint: opts.PricingEndpoint,
			CostdevApiEndpoint: opts.CostdevEndpoint,
			TraceId:            opts.TraceID,
			OrgId:              &opts.OrgID,
		},
	}

	taggableResources := make([]*provider.Resource, 0, len(response.Tree.GetUnsupportedResources()))
	for _, res := range response.Tree.GetUnsupportedResources() {
		pr := treeresource.ProtoToProviderResource(res)
		if pr == nil {
			continue
		}
		if pr.IsFree {
			pr.IsSupported = true
		}
		if def := res.GetDefinition(); def != nil && !slices.Contains(input.PreviousResourceAddresses, address.FromProto(def.GetAddress()).String()) {
			pr.Action = provider.ResourceAction_CREATE
		}
		projectResult.Resources = append(projectResult.Resources, pr)
		taggableResources = append(taggableResources, pr)
	}

	_ = requiredProviders // No longer used to gate plugin invocation — every loaded provider plugin runs.

	providerPlugins, err := opts.Plugins.ProviderPlugins(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to load provider plugins: %w", err)
	}

	// A static self-hosted pricing API key always wins: it is the only
	// credential a self-hosted Cloud Pricing API accepts, so it must never be
	// overwritten by an OAuth access token. Otherwise refresh the access token
	// once, immediately before the first provider call — skipped entirely when
	// no provider plugins are loaded so we don't burn a refresh for a no-op
	// scan.
	if opts.PricingAPIKey != "" {
		input.Infracost.ApiKey = opts.PricingAPIKey
	} else if len(providerPlugins) > 0 && opts.TokenSource != nil {
		token, err := opts.TokenSource.Token()
		if err != nil {
			return nil, fmt.Errorf("failed to retrieve access token: %w", err)
		}
		input.Infracost.ApiKey = token.AccessToken
	}

	for _, p := range providerPlugins {
		if IsAIProvider(p.Info.GetName()) && !opts.AIEnabled {
			continue
		}
		resp, err := p.Process(ctx, &pluginpb.ProcessRequest{Input: input})
		if err != nil {
			return nil, wrapProviderError(p.Info.GetName(), err)
		}
		output := resp.GetOutput()
		if output == nil {
			continue
		}
		projectResult.Resources = append(projectResult.Resources, output.Resources...)
		taggableResources = append(taggableResources, output.Resources...)
		projectResult.FinopsResults = append(projectResult.FinopsResults, output.FinopsResults...)
	}

	// Evaluate tag policies against provider output plus parser-flagged unsupported resources.
	projectResult.TagPolicyResults = goprotoevent.TagPolicies(opts.TagPolicies).EvaluateAgainstResources(taggableResources, input.ProjectInfo)

	// Compute total monthly cost from resources.
	projectResult.TotalMonthlyCost = TotalMonthlyCostFromResources(projectResult.Resources)

	return projectResult, nil
}

var (
	runTempDirOnce sync.Once
	runTempDirPath string
)

// runTempDir returns a per-process temporary directory for plugin scratch
// space. The parser treats this directory as an allowed containment root for
// repo-referenced reads (var_files and the like), so handing it the bare
// shared os.TempDir() would let a repo-committed config read anything another
// process staged under /tmp. [FIX-548]
func runTempDir() string {
	runTempDirOnce.Do(func() {
		dir, err := os.MkdirTemp("", "infracost-run-")
		if err != nil {
			// Parser-side containment still nests its own subdirectory when
			// handed the bare temp dir, so degrade rather than fail the scan.
			runTempDirPath = os.TempDir()
			return
		}
		runTempDirPath = dir
	})
	return runTempDirPath
}

func buildGenericOptions(opts *ScanProjectOptions) *options.GenericOptions {
	genericOptions := &options.GenericOptions{
		ProjectName:        opts.Project.Name,
		EnvironmentName:    opts.Project.EnvName,
		RepoDirectory:      opts.RootDir,
		TemporaryDirectory: runTempDir(),
		CacheDirectory:     opts.CacheDir,
		WorkingDirectory:   opts.RootDir,
		// Caller-sourced runtime options always travel in GenericOptions, regardless of project
		// type - that is the point of GenericOptions: any plugin that cares reads them, the rest
		// ignore them, and they are never duplicated into the opaque plugin blob. (Workspace and the
		// terraform cloud config are also read outside the plugin.)
		Env:                opts.Project.Env,
		RequiredAttributes: protoAttributeRequirements(namingPolicyAttributeRequirements(opts.FinopsPolicies)),
		Workspace:          opts.Project.Terraform.Workspace,
		FetchAuth:          opts.FetchAuth,
		// Caller-sourced, like FetchAuth: it comes from the process environment, not
		// from the repo's config, so a pull request cannot widen it.
		PrivateSourceAllowlist: opts.PrivateSourceAllowlist,
	}

	if c := opts.Project.Terraform.Cloud; c.Org != "" || c.Workspace != "" || c.Host != "" {
		genericOptions.TerraformCloudConfiguration = &options.TerraformCloudConfiguration{
			Organization: c.Org,
			Workspace:    c.Workspace,
			Hostname:     c.Host,
		}
	}

	return genericOptions
}

// pluginBlobJSON marshals the project's persisted plugins.<key> blob (keyed by the consuming plugin)
// as JSON, returning nil when there is no blob for that key.
func pluginBlobJSON(project *repoconfig.Project, key string, overrides map[string]any) ([]byte, error) {
	blob := project.Plugins[key]
	if blob == nil {
		if len(overrides) == 0 {
			return nil, nil
		}
		return json.Marshal(overrides)
	}
	maps.Copy(blob, overrides)
	return json.Marshal(blob)
}

// protoAttributeRequirements converts the naming-policy attribute requirements into the typed
// GenericOptions form.
func protoAttributeRequirements(reqs []*parserapi.AttributeRequirement) []*options.AttributeRequirement {
	if len(reqs) == 0 {
		return nil
	}
	out := make([]*options.AttributeRequirement, 0, len(reqs))
	for _, r := range reqs {
		if r == nil {
			continue
		}
		out = append(out, &options.AttributeRequirement{ResourceType: r.ResourceType, Attributes: r.Attributes})
	}
	return out
}

type namingValidationSettings struct {
	AttributeValidationRules []string `json:"attributeValidationRules"`
}

func namingPolicyAttributeRequirements(policies []*event.FinopsPolicySettings) []*parserapi.AttributeRequirement {
	grouped := make(map[string]map[string]struct{})
	for _, policy := range policies {
		if len(policy.GetSettings()) <= 2 {
			continue
		}

		var settings namingValidationSettings
		if err := json.Unmarshal([]byte(policy.GetSettings()), &settings); err != nil {
			continue
		}

		for _, rule := range settings.AttributeValidationRules {
			resourceType, attribute, err := parseAttributeValidationRule(rule)
			if err != nil {
				continue
			}
			attrs, ok := grouped[resourceType]
			if !ok {
				attrs = make(map[string]struct{})
				grouped[resourceType] = attrs
			}
			attrs[attribute] = struct{}{}
		}
	}

	reqs := make([]*parserapi.AttributeRequirement, 0, len(grouped))
	for rt, attrs := range grouped {
		names := make([]string, 0, len(attrs))
		for name := range attrs {
			names = append(names, name)
		}
		sort.Strings(names)
		reqs = append(reqs, &parserapi.AttributeRequirement{ResourceType: rt, Attributes: names})
	}
	sort.Slice(reqs, func(i, j int) bool { return reqs[i].ResourceType < reqs[j].ResourceType })
	return reqs
}

func parseAttributeValidationRule(rule string) (resourceType, attribute string, err error) {
	keyRaw, valueRaw, found := strings.Cut(rule, ":")
	if !found {
		return "", "", fmt.Errorf("invalid rule format, expected 'resource_type.attribute: /regex/': %s", rule)
	}

	key := strings.TrimSpace(keyRaw)
	value := strings.TrimSpace(valueRaw)

	resourceType, attribute, found = strings.Cut(key, ".")
	if !found {
		return "", "", fmt.Errorf("invalid attribute key, expected 'resource_type.attribute': %s", key)
	}
	resourceType = strings.TrimSpace(resourceType)
	attribute = strings.TrimSpace(attribute)
	if resourceType == "" || attribute == "" {
		return "", "", fmt.Errorf("invalid attribute key, expected non-empty resource type and attribute: %s", key)
	}

	if len(value) < 2 || value[0] != '/' || value[len(value)-1] != '/' {
		return "", "", fmt.Errorf("invalid regex literal, expected /pattern/: %s", value)
	}
	if _, err := regexp.Compile(value[1 : len(value)-1]); err != nil {
		return "", "", err
	}

	return resourceType, attribute, nil
}

func GetRequiredProvidersFromTree(tree *treepb.Tree) []provider.Provider {
	if tree == nil {
		return nil
	}

	seen := make(map[provider.Provider]struct{})
	for raw := range tree.GetProviders() {
		if raw == "azure" {
			raw = "azurerm"
		}
		p := providerconv.ToProto(raw)
		if p == provider.Provider_PROVIDER_UNSPECIFIED {
			logging.Debugf("skipping unsupported provider: %s", raw)
			continue
		}
		seen[p] = struct{}{}
	}

	out := make([]provider.Provider, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	providerOrder := map[provider.Provider]int{
		provider.Provider_PROVIDER_AWS:     0,
		provider.Provider_PROVIDER_GOOGLE:  1,
		provider.Provider_PROVIDER_AZURERM: 2,
	}
	sort.Slice(out, func(i, j int) bool { return providerOrder[out[i]] < providerOrder[out[j]] })
	return out
}

// GetRequiredProviders extracts the set of cloud providers required by a Terraform
// module result. Returns the set of unsupported provider prefixes.
func GetRequiredProviders(result *terraform.ModuleResult, providers map[provider.Provider]struct{}) map[string]struct{} {
	unsupported := make(map[string]struct{})
	for _, resource := range result.Resources {
		raw, _, _ := strings.Cut(resource.Type, "_")
		if p := providerconv.ToProto(raw); p != provider.Provider_PROVIDER_UNSPECIFIED {
			providers[p] = struct{}{}
			continue
		}
		unsupported[raw] = struct{}{}
	}
	for _, module := range result.Modules {
		for _, r := range module.Results {
			us := GetRequiredProviders(r, providers)
			for k := range us {
				unsupported[k] = struct{}{}
			}
		}
	}
	return unsupported
}
