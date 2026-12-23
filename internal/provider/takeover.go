package provider

import (
	"errors"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

const (
	takeoverHint     = "Apply takeover = true on this resource first to make OpenTofu the owner."
	importHint       = "To let OpenTofu manage it, import it first; takeover = true then applies to its next change."
	forceDestroyHint = "If the zone itself has another owner, apply takeover = true on this resource first. If it holds record sets of others, apply force_destroy = true first to delete them too."
)

func takeoverAttribute() schema.BoolAttribute {
	return schema.BoolAttribute{
		Optional:    true,
		Description: "Whether to take the object over from another owner before changing or deleting it. Without it, such a change is refused. It must be applied before it works for a deletion or a replacement. An object that OpenTofu does not know must still be imported.",
	}
}

// takeOver sends the request for a takeover, if the configuration has asked for
// one. The provider does not know who it is to the API, so it does not look at
// the owner first.
func takeOver(wanted types.Bool, request func() (*http.Response, error)) error {
	if !wanted.ValueBool() {
		return nil
	}
	response, err := request()
	if err != nil {
		return err
	}
	_, err = readWithStatus(http.StatusOK, response)
	return err
}

// hinted adds what to do in OpenTofu to a conflict that is about the owner. A
// conflict about a setting names the setting.
func hinted(err error, hint string) error {
	var refused *refusal
	if !errors.As(err, &refused) || refused.status != http.StatusConflict || refused.problem.Errors != nil && len(*refused.problem.Errors) > 0 {
		return err
	}
	refused.hint = hint
	return err
}

// hintedImport adds the import to a creation's conflict with the same object.
// The API does not tell that from other conflicts, such as one with a CNAME, so
// find looks for the object.
func hintedImport(err error, find func() error) error {
	var refused *refusal
	if errors.As(err, &refused) && refused.status == http.StatusConflict && find() == nil {
		refused.hint = importHint
	}
	return err
}
