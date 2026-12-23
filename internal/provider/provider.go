// Package provider is the OpenTofu provider, written by hand on the generated
// API client (ADR 0006).
package provider

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"time"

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
	requestTimeout     = time.Minute

	urlVariable         = "CADASTRE_URL"
	tokenVariable       = "CADASTRE_TOKEN"
	passwordVariable    = "CADASTRE_PASSWORD"
	certificateVariable = "CADASTRE_CA_CERTIFICATE_FILE"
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
				Description: "The address of a node's API, such as https://192.0.2.1:8443. The default is the environment variable " + urlVariable + ".",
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
				Description: "A PEM file with the only certificates to trust for the API. The default is the environment variable " + certificateVariable + ", and without either, the certificates that the system trusts.",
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
	address := setting("url", config.URL, urlVariable)
	token := setting("token", config.Token, tokenVariable)
	password := setting("password", config.Password, passwordVariable)
	certificateFile := setting("ca_certificate_file", config.CACertificateFile, certificateVariable)
	if resp.Diagnostics.HasError() {
		return
	}

	// The credentials go with every request, so they must not leave without TLS.
	if parsed, err := url.Parse(address); err != nil || parsed.Scheme != "https" || parsed.Host == "" {
		resp.Diagnostics.AddAttributeError(path.Root("url"), "The API's address is missing or invalid",
			fmt.Sprintf("Set url or %s to an address such as https://192.0.2.1:8443.", urlVariable))
	}
	login := chooseCredentials(config, credentials{token, password}, &resp.Diagnostics)
	roots, err := trustedRoots(certificateFile)
	if err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("ca_certificate_file"), "The CA certificate cannot be used", err.Error())
	}
	if resp.Diagnostics.HasError() {
		return
	}

	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{RootCAs: roots}
	api, err := client.NewClient(address,
		client.WithHTTPClient(&http.Client{
			Transport: transport,
			Timeout:   requestTimeout,
			// Go would send the credentials along, even to http on the same host.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}),
		client.WithRequestEditorFn(login.authorize))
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

// trustedRoots returns nil, which means the system's certificates, without a file.
func trustedRoots(file string) (*x509.CertPool, error) {
	if file == "" {
		return nil, nil
	}
	pem, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("%s has no PEM certificate", file)
	}
	return roots, nil
}

func (cadastre) Resources(context.Context) []func() resource.Resource {
	return []func() resource.Resource{
		func() resource.Resource { return &zoneResource{} },
		func() resource.Resource { return &recordSetResource{} },
		func() resource.Resource { return &upstreamResource{} },
		func() resource.Resource { return &clientAccessResource{} },
		func() resource.Resource { return &networkResource{} },
		func() resource.Resource { return &clientGroupResource{} },
		func() resource.Resource { return &filteringPolicyResource{} },
		func() resource.Resource { return &defaultFilteringPolicyResource{} },
		func() resource.Resource { return &tokenResource{} },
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
