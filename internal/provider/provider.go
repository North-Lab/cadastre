// Package provider is the OpenTofu provider, written by hand on the generated
// API client (ADR 0006).
package provider

import (
	"context"
	"fmt"
	"net/http"
	"os"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/provider/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/North-Lab/cadastre/internal/client"
)

const (
	emergencyAdminUser = "admin"

	tokenVariable    = "CADASTRE_TOKEN"
	passwordVariable = "CADASTRE_PASSWORD"
)

type cadastre struct{}

func New() provider.Provider { return cadastre{} }

func (cadastre) Metadata(_ context.Context, _ provider.MetadataRequest, resp *provider.MetadataResponse) {
	resp.TypeName = "cadastre"
}

func (cadastre) Schema(_ context.Context, _ provider.SchemaRequest, resp *provider.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Manages Cadastre through its API.",
		Attributes: map[string]schema.Attribute{
			"url": schema.StringAttribute{
				Optional:    true,
				Description: "The address of a node's API, such as https://192.0.2.1:8443. The default is the environment variable " + client.URLVariable + ".",
			},
			"token": schema.StringAttribute{
				Optional:    true,
				Sensitive:   true,
				Description: "An API token. A read-only one is enough for a plan. The default is the environment variable " + tokenVariable + ".",
			},
			"password": schema.StringAttribute{
				Optional:    true,
				Sensitive:   true,
				Description: "The emergency admin's password, in place of a token. The default is the environment variable " + passwordVariable + ".",
			},
			"ca_certificate_file": schema.StringAttribute{
				Optional:    true,
				Description: "A PEM file with the only certificates to trust for the API. The default is the environment variable " + client.CertificateVariable + ", and without either, the certificates that the system trusts.",
			},
		},
	}
}

type providerModel struct {
	URL               types.String `tfsdk:"url"`
	Token             types.String `tfsdk:"token"`
	Password          types.String `tfsdk:"password"`
	CACertificateFile types.String `tfsdk:"ca_certificate_file"`
}

func (cadastre) Configure(ctx context.Context, req provider.ConfigureRequest, resp *provider.ConfigureResponse) {
	var config providerModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}
	setting := func(name string, value types.String, variable string) string {
		if value.IsUnknown() {
			resp.Diagnostics.AddAttributeError(path.Root(name), "The provider needs a value that is not known yet",
				fmt.Sprintf("%s depends on something that OpenTofu has not created. Create that first, or set %s.", name, variable))
		}
		if value.IsNull() {
			return os.Getenv(variable)
		}
		return value.ValueString()
	}
	address := setting("url", config.URL, client.URLVariable)
	token := setting("token", config.Token, tokenVariable)
	password := setting("password", config.Password, passwordVariable)
	certificateFile := setting("ca_certificate_file", config.CACertificateFile, client.CertificateVariable)
	if resp.Diagnostics.HasError() {
		return
	}

	if err := client.CheckAddress(address); err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("url"), "The API's address is missing or invalid",
			fmt.Sprintf("Set url or %s to the address of a node's API: %s.", client.URLVariable, err))
	}
	login := chooseCredentials(config, credentials{token, password}, &resp.Diagnostics)
	roots, err := client.TrustedRoots(certificateFile)
	if err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("ca_certificate_file"), "The CA certificate cannot be used", err.Error())
	}
	if resp.Diagnostics.HasError() {
		return
	}

	api, err := client.NewClient(address, client.WithHTTPClient(client.HTTPClient(roots)), client.WithRequestEditorFn(login.authorize))
	if err != nil {
		resp.Diagnostics.AddError("The API client cannot be made", err.Error())
		return
	}
	resp.ResourceData = api
	resp.DataSourceData = api
}

// credentials holds a token or the emergency admin's password.
type credentials struct{ token, password string }

// chooseCredentials picks the one to use from what the block and the variables
// gave. One in the block wins over both variables.
func chooseCredentials(config providerModel, given credentials, diags *diag.Diagnostics) credentials {
	if config.Token.IsNull() && !config.Password.IsNull() {
		given.token = ""
	}
	if config.Password.IsNull() && !config.Token.IsNull() {
		given.password = ""
	}
	const eitherOne = "Set token or " + tokenVariable + " to an API token, or password or " + passwordVariable + " to the emergency admin's password."
	switch {
	case given.token != "" && given.password != "":
		diags.AddAttributeError(path.Root("token"), "There are both a token and a password", eitherOne)
	case given.token == "" && given.password == "" && !config.Token.IsNull():
		diags.AddAttributeError(path.Root("token"), "The token is empty", eitherOne)
	case given.token == "" && given.password == "":
		diags.AddAttributeError(path.Root("password"), "The credentials are missing", eitherOne)
	}
	return given
}

func (c credentials) authorize(_ context.Context, r *http.Request) error {
	if c.token != "" {
		r.Header.Set("Authorization", "Bearer "+c.token)
	} else {
		r.SetBasicAuth(emergencyAdminUser, c.password)
	}
	return nil
}

func (cadastre) Resources(context.Context) []func() resource.Resource {
	return []func() resource.Resource{
		func() resource.Resource { return &zoneResource{} },
		func() resource.Resource { return &recordSetResource{} },
		newUpstreamResource,
		newForwardingRuleResource,
		func() resource.Resource { return &staleAnswersResource{} },
		func() resource.Resource { return &queryLogResource{} },
		func() resource.Resource { return &clientAccessResource{} },
		func() resource.Resource { return &auditRetentionResource{} },
		newNetworkResource,
		newClientGroupResource,
		newFilteringPolicyResource,
		newBlocklistResource,
		func() resource.Resource { return &defaultFilteringPolicyResource{} },
		func() resource.Resource { return &tokenResource{} },
		newUpdateKeyResource,
		func() resource.Resource { return &identityProviderResource{} },
	}
}

func (cadastre) DataSources(context.Context) []func() datasource.DataSource {
	return []func() datasource.DataSource{
		func() datasource.DataSource { return &zoneData{} },
		func() datasource.DataSource { return &recordSetData{} },
	}
}

// configured holds the API client of a resource or data source.
type configured struct{ api *client.Client }

// use takes what Configure stored. It is nil while OpenTofu only validates.
func (c *configured) use(data any, diags *diag.Diagnostics) {
	if data == nil {
		return
	}
	api, ok := data.(*client.Client)
	if !ok {
		diags.AddError("The provider has a bug", fmt.Sprintf("Its configuration is a %T.", data))
		return
	}
	c.api = api
}
