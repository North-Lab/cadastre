package provider

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"

	"github.com/North-Lab/cadastre/internal/client"
)

// refusal is an answer from the API that says why it did not do as asked.
type refusal struct {
	status  int
	problem client.ErrorModel
}

func (r *refusal) Error() string {
	if r.problem.Detail != nil {
		return *r.problem.Detail
	}
	return http.StatusText(r.status)
}

// call reads the answer to one of the generated client's requests.
func call[T any](response *http.Response, err error) (T, error) {
	var result T
	body, err := read(response, err)
	if err != nil {
		return result, err
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return result, fmt.Errorf("the answer cannot be read: %w", err)
	}
	return result, nil
}

func read(response *http.Response, err error) ([]byte, error) {
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, err
	}
	if response.StatusCode >= 200 && response.StatusCode < 300 {
		return body, nil
	}
	refused := &refusal{status: response.StatusCode}
	// Something in front of the API, or a wrong address, can answer too. Its
	// 404 must not look like an object that was deleted.
	if !strings.HasPrefix(response.Header.Get("Content-Type"), "application/problem+json") || json.Unmarshal(body, &refused.problem) != nil {
		return nil, fmt.Errorf("%s answered %s, but not as Cadastre's API does", response.Request.URL.Redacted(), response.Status)
	}
	return nil, refused
}

func isMissing(err error) bool {
	var refused *refusal
	return errors.As(err, &refused) && refused.status == http.StatusNotFound
}

// report adds one error for each fault the API named, at its attribute.
func report(diags *diag.Diagnostics, summary string, err error) {
	var refused *refusal
	if !errors.As(err, &refused) || refused.problem.Errors == nil || len(*refused.problem.Errors) == 0 {
		diags.AddError(summary, err.Error())
		return
	}
	for _, fault := range *refused.problem.Errors {
		reason := refused.Error()
		if fault.Message != nil {
			reason = *fault.Message
		}
		at, setting, ok := attribute(fault.Location)
		if !ok {
			diags.AddError(summary, reason)
			continue
		}
		if setting != "" {
			reason = setting + ": " + reason
		}
		diags.AddAttributeError(at, summary, reason)
	}
}

// attribute turns the API's body.soa.refresh into the attribute soa and the
// setting soa.refresh. OpenTofu cannot point inside an attribute, so the text
// of the error must name the setting.
func attribute(location *string) (at path.Path, setting string, ok bool) {
	if location == nil {
		return path.Empty(), "", false
	}
	field, ok := strings.CutPrefix(*location, "body.")
	if !ok {
		return path.Empty(), "", false
	}
	field, _, _ = strings.Cut(field, "[")
	root, _, nested := strings.Cut(field, ".")
	if nested {
		setting = field
	}
	return path.Root(root), setting, true
}
