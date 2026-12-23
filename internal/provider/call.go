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
	"github.com/North-Lab/cadastre/internal/problem"
)

// refusal is an answer from the API that says why it did not do as asked.
type refusal struct {
	status  int
	problem client.ErrorModel
	// hint is what to do about it in OpenTofu, or empty.
	hint string
}

func (r *refusal) Error() string {
	reason := http.StatusText(r.status)
	if r.problem.Detail != nil {
		reason = *r.problem.Detail
	}
	return r.withHint(reason)
}

func (r *refusal) withHint(reason string) string {
	if r.hint == "" {
		return reason
	}
	return reason + ". " + r.hint
}

// object is what the API answers with. isComplete needs a case for each.
type object interface {
	client.Zone | client.RecordSet | client.APIToken | client.CreatedAPIToken | client.Upstream | client.ClientAccess | client.AuditRetention |
		client.ForwardingRule | client.ForwardingRuleList | client.StaleAnswers | client.QueryLog | client.SnapshotSchedule |
		client.Network | client.ClientGroup | client.FilteringPolicy | client.DefaultFilteringPolicy |
		client.NetworkList | client.ClientGroupList | client.FilteringPolicyList | client.Blocklist | client.BlocklistList |
		client.ZoneList | client.RecordSetList | client.APITokenList | client.UpstreamList |
		client.UpdateKey | client.UpdateKeyList |
		client.VirtualIP | client.VirtualIPList |
		client.IdentityProvider
}

// isComplete tells the API's objects from other JSON, which decodes too.
func isComplete[T object](result T) bool {
	switch result := any(result).(type) {
	case client.Zone:
		return result.Id != ""
	case client.RecordSet:
		return result.Id != ""
	case client.Upstream:
		return result.Id != ""
	case client.UpstreamList:
		return result.Upstreams != nil
	case client.ClientAccess:
		return result.Id != ""
	case client.ForwardingRule:
		return result.Id != ""
	case client.ForwardingRuleList:
		return result.ForwardingRules != nil
	case client.StaleAnswers:
		return result.Id != ""
	case client.SnapshotSchedule:
		return result.Id != ""
	case client.QueryLog:
		return result.Id != ""
	case client.AuditRetention:
		return result.Id != ""
	case client.Network:
		return result.Id != ""
	case client.NetworkList:
		return result.Networks != nil
	case client.ClientGroup:
		return result.Id != ""
	case client.ClientGroupList:
		return result.ClientGroups != nil
	case client.FilteringPolicy:
		return result.Id != ""
	case client.FilteringPolicyList:
		return result.FilteringPolicies != nil
	case client.Blocklist:
		return result.Id != ""
	case client.BlocklistList:
		return result.Blocklists != nil
	case client.DefaultFilteringPolicy:
		return result.Id != ""
	case client.APIToken:
		return result.Id != ""
	case client.CreatedAPIToken:
		return result.Id != "" && result.Value != ""
	case client.UpdateKey:
		return result.Id != ""
	case client.UpdateKeyList:
		return result.UpdateKeys != nil
	case client.VirtualIP:
		return result.Id != ""
	case client.VirtualIPList:
		return result.VirtualIps != nil
	case client.IdentityProvider:
		return result.Id != ""
	case client.APITokenList:
		return result.Tokens != nil
	case client.ZoneList:
		return result.Zones != nil
	case client.RecordSetList:
		return result.RecordSets != nil
	default:
		panic(fmt.Sprintf("the provider does not know how to check a %T", result))
	}
}

// call reads the answer to one of the generated client's requests.
func call[T object](response *http.Response, err error) (T, error) {
	var result T
	body, err := read(response, err)
	if err != nil {
		return result, err
	}
	if json.Unmarshal(body, &result) != nil || !isComplete(result) {
		return result, notFromAPI(response)
	}
	return result, nil
}

func notFromAPI(response *http.Response) error {
	return fmt.Errorf("%s answered %s, but not as Cadastre's API does", response.Request.URL.Redacted(), response.Status)
}

var errExists = errors.New("the same object already exists; import it if nothing else manages it, or add a moved block if its block has a new name here")

var successes = map[string]int{
	http.MethodGet:    http.StatusOK,
	http.MethodPut:    http.StatusOK,
	http.MethodPost:   http.StatusCreated,
	http.MethodDelete: http.StatusNoContent,
}

func read(response *http.Response, err error) ([]byte, error) {
	if err != nil {
		return nil, err
	}
	method := response.Request.Method
	if method == http.MethodPost && response.StatusCode == http.StatusOK {
		response.Body.Close()
		return nil, errExists
	}
	return readWithStatus(successes[method], response)
}

func readWithStatus(success int, response *http.Response) ([]byte, error) {
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, err
	}
	if response.StatusCode == success {
		return body, nil
	}
	refused := &refusal{status: response.StatusCode}
	// Something in front of the API, or a wrong address, can answer too. Its
	// 404 must not look like an object that was deleted.
	if !strings.HasPrefix(response.Header.Get("Content-Type"), "application/problem+json") || json.Unmarshal(body, &refused.problem) != nil {
		return nil, notFromAPI(response)
	}
	if refused.problem.Type != nil {
		refused.hint = hints[problem.Type(*refused.problem.Type)]
	}
	return nil, refused
}

func isMissing(err error) bool { return isRefusal(err, http.StatusNotFound) }

func isConflict(err error) bool { return isRefusal(err, http.StatusConflict) }

func isRefusal(err error, status int) bool {
	var refused *refusal
	return errors.As(err, &refused) && refused.status == status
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
			reason = refused.withHint(*fault.Message)
		}
		var field string
		if fault.Location != nil {
			field, _ = strings.CutPrefix(*fault.Location, "body.")
		}
		addFault(diags, summary, field, reason)
	}
}

// addFault puts an error at the attribute that holds a field of the API, such
// as soa.refresh or values[1]. OpenTofu cannot point inside an attribute, so
// the text names the setting.
func addFault(diags *diag.Diagnostics, summary, field, reason string) {
	field, _, _ = strings.Cut(field, "[")
	attribute, _, nested := strings.Cut(field, ".")
	if nested {
		reason = field + ": " + reason
	}
	if attribute == "" {
		diags.AddError(summary, reason)
		return
	}
	diags.AddAttributeError(path.Root(attribute), summary, reason)
}
