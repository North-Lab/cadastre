package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/oidc"
)

var errSessionEnded = errors.New("your session has ended; run cadastre login")

func loginCommand(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("cadastre login", flag.ContinueOnError)
	flags.SetOutput(stderr)
	address := flags.String("url", os.Getenv(client.URLVariable), "the `address` of a node's API; the default is "+client.URLVariable)
	certificateFile := flags.String("ca-certificate-file", os.Getenv(client.CertificateVariable), "a PEM `file` with the only certificates to trust for the API; the default is "+client.CertificateVariable)
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() > 0 {
		fmt.Fprintf(stderr, "cadastre login: unexpected argument %q\n", flags.Arg(0))
		return 2
	}
	return exitCode(stderr, "login", login(context.Background(), *address, *certificateFile, stdout))
}

func login(ctx context.Context, address, certificateFile string, stdout io.Writer) error {
	if address == "" {
		return fmt.Errorf("set -url or %s to the address of a node's API, such as https://192.0.2.1:8443", client.URLVariable)
	}
	if certificateFile != "" {
		absolute, err := filepath.Abs(certificateFile)
		if err != nil {
			return err
		}
		certificateFile = absolute
	}
	saved := savedSession{URL: address, CACertificateFile: certificateFile}
	api, err := saved.connect()
	if err != nil {
		return err
	}
	provider, err := api.GetLoginWithResponse(ctx)
	if err != nil {
		return err
	}
	if provider.JSON200 == nil {
		return refusal(provider.HTTPResponse, provider.ApplicationproblemJSON404, provider.ApplicationproblemJSON503)
	}
	idToken, err := oidc.LogIn(ctx, provider.JSON200.Issuer, provider.JSON200.ClientId, func(address, code string) {
		fmt.Fprintf(stdout, "Open %s in a browser and enter the code %s\nWaiting for you to approve the login...\n", address, code)
	})
	if err != nil {
		return err
	}
	created, err := api.CreateSessionWithResponse(ctx, client.NewSession{IdToken: idToken})
	if err != nil {
		return err
	}
	if created.JSON201 == nil {
		return refusal(created.HTTPResponse, created.ApplicationproblemJSON401, created.ApplicationproblemJSON403,
			created.ApplicationproblemJSON404, created.ApplicationproblemJSON409, created.ApplicationproblemJSON429, created.ApplicationproblemJSON503)
	}
	saved.Value = created.JSON201.Value
	if err := saved.save(); err != nil {
		return errors.Join(fmt.Errorf("the session was not stored: %w", err), saved.end(ctx))
	}
	fmt.Fprintf(stdout, "Logged in as %s with the role %s until %s\n",
		created.JSON201.Subject, created.JSON201.Role, created.JSON201.ExpiresAt.Local().Format("2006-01-02 15:04 MST"))
	return nil
}

func logoutCommand(stdout, stderr io.Writer) int {
	return exitCode(stderr, "logout", logout(context.Background(), stdout))
}

// logout keeps the file unless the session has ended on the server, because
// nothing else could end it then.
func logout(ctx context.Context, stdout io.Writer) error {
	saved, err := loadSession()
	if err != nil {
		return err
	}
	if err := saved.end(ctx); err != nil {
		return fmt.Errorf("the session still works until it expires, so try again: %w", err)
	}
	if err := forgetSession(); err != nil {
		return err
	}
	fmt.Fprintln(stdout, "Logged out")
	return nil
}

func statusCommand(stdout, stderr io.Writer) int {
	return exitCode(stderr, "status", status(context.Background(), stdout))
}

func status(ctx context.Context, stdout io.Writer) error {
	saved, err := loadSession()
	if err != nil {
		return err
	}
	api, err := saved.connect()
	if err != nil {
		return err
	}
	session, err := api.GetSessionWithResponse(ctx)
	if err != nil {
		return err
	}
	if session.StatusCode() == http.StatusUnauthorized {
		return errSessionEnded
	}
	if session.JSON200 == nil {
		return refusal(session.HTTPResponse, session.ApplicationproblemJSON403, session.ApplicationproblemJSON503)
	}
	node, err := api.GetStatusWithResponse(ctx)
	if err != nil {
		return err
	}
	if node.JSON200 == nil {
		return refusal(node.HTTPResponse, node.ApplicationproblemJSON503)
	}
	leader, quorum := "none", "no"
	if node.JSON200.LeaderId != nil {
		leader = *node.JSON200.LeaderId
	}
	if node.JSON200.Quorum {
		quorum = "yes"
	}
	var nodes []string
	for _, n := range node.JSON200.Nodes {
		nodes = append(nodes, n.Id)
	}
	format := fmt.Sprint(node.JSON200.Format.InUse)
	if waits := node.JSON200.Format.Waits; waits != nil {
		format += " (" + *waits + ")"
	}
	fmt.Fprintf(stdout, "Address:  %s\nNode:     %s\nLeader:   %s\nQuorum:   %s\nFormat:   %s\nNodes:    %s\nYou:      %s\nRole:     %s\nExpires:  %s\n",
		saved.URL, node.JSON200.NodeId, leader, quorum, format, strings.Join(nodes, ", "),
		session.JSON200.Subject, session.JSON200.Role, session.JSON200.ExpiresAt.Local().Format("2006-01-02 15:04 MST"))
	return nil
}

// end ends the session on the server. One that has already ended is no error.
func (s savedSession) end(ctx context.Context) error {
	api, err := s.connect()
	if err != nil {
		return err
	}
	ended, err := api.DeleteSessionWithResponse(ctx)
	if err != nil {
		return err
	}
	if code := ended.StatusCode(); code != http.StatusNoContent && ended.ApplicationproblemJSON401 == nil && ended.ApplicationproblemJSON404 == nil {
		return refusal(ended.HTTPResponse, ended.ApplicationproblemJSON503)
	}
	return nil
}

func (s savedSession) connect() (*client.ClientWithResponses, error) {
	if err := client.CheckAddress(s.URL); err != nil {
		return nil, fmt.Errorf("the address of the node cannot be used: %w", err)
	}
	roots, err := client.TrustedRoots(s.CACertificateFile)
	if err != nil {
		return nil, fmt.Errorf("the CA certificate cannot be used: %w", err)
	}
	return client.NewClientWithResponses(s.URL, client.WithHTTPClient(client.HTTPClient(roots)),
		client.WithRequestEditorFn(func(_ context.Context, r *http.Request) error {
			if s.Value != "" {
				r.Header.Set("Authorization", "Bearer "+s.Value)
			}
			return nil
		}))
}

// refusal returns the API's own reason, from the one answer that is not nil.
func refusal(response *http.Response, answers ...*client.ErrorModel) error {
	for _, answer := range answers {
		if answer != nil && answer.Detail != nil {
			return errors.New(*answer.Detail)
		}
	}
	return fmt.Errorf("%s answered %s", response.Request.URL.Redacted(), response.Status)
}

func exitCode(stderr io.Writer, command string, err error) int {
	if err != nil {
		fmt.Fprintf(stderr, "cadastre %s: %v\n", command, err)
		return 1
	}
	return 0
}
