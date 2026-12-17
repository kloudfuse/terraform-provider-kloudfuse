package provider

import (
	"context"
	"os"
	"strconv"
	"strings"
	"unicode"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/provider/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/kloudfuse/terraform-provider-kloudfuse/internal/client"
)

const (
	envURL      = "KLOUDFUSE_URL"
	envToken    = "KLOUDFUSE_TOKEN"
	envInsecure = "KLOUDFUSE_INSECURE_SKIP_VERIFY"
)

var _ provider.Provider = &KloudfuseProvider{}

// KloudfuseProvider manages configuration inside a running Kloudfuse install.
type KloudfuseProvider struct {
	// version is set by goreleaser on release, "dev" for local builds and
	// "test" in tests.
	version string
}

// KloudfuseProviderModel is the provider block.
type KloudfuseProviderModel struct {
	URL                types.String `tfsdk:"url"`
	Token              types.String `tfsdk:"token"`
	InsecureSkipVerify types.Bool   `tfsdk:"insecure_skip_verify"`
}

func (p *KloudfuseProvider) Metadata(ctx context.Context, req provider.MetadataRequest, resp *provider.MetadataResponse) {
	resp.TypeName = "kloudfuse"
	resp.Version = p.version
}

func (p *KloudfuseProvider) Schema(ctx context.Context, req provider.SchemaRequest, resp *provider.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Manages configuration inside a running Kloudfuse install through Kloudfuse APIs. " +
			"Installing and upgrading Kloudfuse itself stays with Helm.\n\n" +
			"Requires a Kloudfuse release with Terraform provider support. At the start of every run the provider " +
			"reads the install's capabilities and checks that it enforces the \"Managed by Terraform\" edit lock, " +
			"and stops with an error on releases without them. Each resource is also checked against the install's " +
			"capabilities before it's planned (for example, types that need a disabled stream are refused); destroying " +
			"a resource whose type became unavailable stays possible. The release check runs for every command, " +
			"including `terraform destroy` and reading `kloudfuse_capabilities`, so those also need a reachable " +
			"install with Terraform support. The token needs the `Admin` role to make changes.",
		Attributes: map[string]schema.Attribute{
			"url": schema.StringAttribute{
				MarkdownDescription: "Base URL of the Kloudfuse install, for example `https://kfuse.example.com`. " +
					"Can also be set with the `" + envURL + "` environment variable.",
				Optional: true,
			},
			"token": schema.StringAttribute{
				MarkdownDescription: "API token, sent as a bearer token. Leading and trailing whitespace is removed. " +
					"Can also be set with the `" + envToken + "` environment variable.",
				Optional:  true,
				Sensitive: true,
			},
			"insecure_skip_verify": schema.BoolAttribute{
				MarkdownDescription: "Skip TLS certificate verification. Only for test installs with self-signed certificates. " +
					"Can also be set with the `" + envInsecure + "` environment variable.",
				Optional: true,
			},
		},
	}
}

func (p *KloudfuseProvider) Configure(ctx context.Context, req provider.ConfigureRequest, resp *provider.ConfigureResponse) {
	var data KloudfuseProviderModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}

	for attr, v := range map[string]interface{ IsUnknown() bool }{
		"url": data.URL, "token": data.Token, "insecure_skip_verify": data.InsecureSkipVerify,
	} {
		if v.IsUnknown() {
			resp.Diagnostics.AddAttributeError(path.Root(attr), "Unknown provider configuration",
				"The provider can't be configured with a value that is only known after apply. "+
					"Set it to a static value or use the environment variable.")
		}
	}
	if resp.Diagnostics.HasError() {
		return
	}

	url := stringOrEnv(data.URL, envURL)
	token := stringOrEnv(data.Token, envToken)
	insecure := false
	if !data.InsecureSkipVerify.IsNull() {
		insecure = data.InsecureSkipVerify.ValueBool()
	} else if v := os.Getenv(envInsecure); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			resp.Diagnostics.AddAttributeError(path.Root("insecure_skip_verify"), "Invalid "+envInsecure,
				"Expected true or false, got "+strconv.Quote(v)+".")
			return
		}
		insecure = b
	}

	if url == "" {
		resp.Diagnostics.AddAttributeError(path.Root("url"), "Missing Kloudfuse URL",
			"Set url in the provider block or the "+envURL+" environment variable.")
	}
	token, tokenErr := normalizeToken(token)
	if tokenErr != "" {
		resp.Diagnostics.AddAttributeError(path.Root("token"), "Invalid Kloudfuse token", tokenErr)
	} else if token == "" {
		resp.Diagnostics.AddAttributeError(path.Root("token"), "Missing Kloudfuse token",
			"Set token in the provider block or the "+envToken+" environment variable.")
	}
	if resp.Diagnostics.HasError() {
		return
	}

	c, err := client.New(client.Config{
		URL:                url,
		Token:              token,
		InsecureSkipVerify: insecure,
		UserAgent:          "terraform-provider-kloudfuse/" + p.version,
	})
	if err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("url"), "Invalid provider configuration", err.Error())
		return
	}

	checkInstall(ctx, c, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}

	resp.DataSourceData = c
	resp.ResourceData = c
}

// normalizeToken trims surrounding whitespace, so token = file("token.txt")
// with a trailing newline works, and rejects whitespace or control characters
// inside the token, which would make every request fail with an invalid
// header error. It returns a non-empty message when the token is invalid.
func normalizeToken(token string) (string, string) {
	token = strings.TrimSpace(token)
	for _, r := range token {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return "", "The token contains whitespace or control characters. " +
				"Check that it was copied whole and, when read from a file, that the file holds only the token."
		}
	}
	return token, ""
}

func stringOrEnv(v types.String, env string) string {
	if !v.IsNull() && v.ValueString() != "" {
		return v.ValueString()
	}
	return os.Getenv(env)
}

func (p *KloudfuseProvider) Resources(ctx context.Context) []func() resource.Resource {
	return []func() resource.Resource{
		NewPolicyResource,
		NewTeamResource,
		NewServiceAccountResource,
		NewServiceAccountTokenResource,
		NewQueryPriorityResource,
		NewQueryClassDefaultsResource,
		NewUserResource,
		NewFolderResource,
		NewDashboardResource,
		NewFolderPermissionResource,
		NewContactPointResource,
		NewMuteTimingResource,
		NewMessageTemplateResource,
		NewAlertResource,
		NewSLOResource,
		NewDerivedMetricResource,
		NewMetricShapingRuleResource,
		NewRateControlPolicyResource,
		NewRemapConfigResource,
		NewLogPipelinesResource, NewLogParserSettingsResource,
		NewIngestKeyResource,
		NewScheduledSearchResource, NewScheduledViewResource,
		NewFavoriteFacetResource,
		NewLookupTableResource,
		NewRumApplicationResource,
		NewRumCustomFacetResource,
		NewArchivesResource,
		NewLlmModelPriceResource,
		NewSavedQueryResource,
		NewTieredStoragePolicyResource,
		NewTieredStorageCacheResource,
	}
}

func (p *KloudfuseProvider) DataSources(ctx context.Context) []func() datasource.DataSource {
	return []func() datasource.DataSource{
		NewFolderDataSource,
		NewCapabilitiesDataSource,
		NewContactPointDataSource,
		NewAPMServiceDataSource,
		NewRumApplicationDataSource,
	}
}

// New returns a provider factory for the given version.
func New(version string) func() provider.Provider {
	return func() provider.Provider {
		return &KloudfuseProvider{version: version}
	}
}
