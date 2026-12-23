package provider

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/North-Lab/cadastre/internal/problem"
)

const importHint = "To let OpenTofu manage it, import it first; takeover = true then applies to its next change."

// hints say what to do in OpenTofu about each type of refusal.
var hints = map[problem.Type]string{
	problem.NotOwner:        "Apply takeover = true on this resource first to make OpenTofu the owner.",
	problem.ZoneHoldsOthers: "Apply force_destroy = true on this resource first to delete them too.",
	problem.UpstreamInRule:  "OpenTofu deletes an upstream before it changes a rule that named it. Apply the change to the rule first, or apply create_before_destroy = true in this resource's lifecycle block before you remove it.",
}

func takeoverAttribute() schema.BoolAttribute {
	return schema.BoolAttribute{
		Optional:    true,
		Description: "Whether to take the object over from another owner before changing or deleting it. Without it, such a change is refused. It must be applied before it works for a deletion or a replacement. An object that OpenTofu does not know must still be imported.",
	}
}

type request func() (*http.Response, error)

// changeOwned changes an object, and takes it over first if the configuration
// has asked for that.
func changeOwned[T object](takeover types.Bool, takeOver, change request) (T, error) {
	if err := takeOverIf(takeover, takeOver); err != nil {
		var none T
		return none, err
	}
	return call[T](change())
}

// deleteOwned does the same for a deletion. An object that is already gone is
// not an error.
func deleteOwned(takeover types.Bool, takeOver, deletion request) error {
	if err := takeOverIf(takeover, takeOver); err != nil {
		return err
	}
	if _, err := read(deletion()); !isMissing(err) {
		return err
	}
	return nil
}

// takeOverIf does not look at the owner first, because the provider does not
// know who it is to the API. A missing object is left to the next request to
// report, because the defaults of client access can be changed but not taken over.
func takeOverIf(wanted types.Bool, takeOver request) error {
	if !wanted.ValueBool() {
		return nil
	}
	response, err := takeOver()
	if err != nil {
		return err
	}
	if _, err := readWithStatus(http.StatusOK, response); !isMissing(err) {
		return err
	}
	return nil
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

// hintedSingletonImport does the same for an object that there is only one of,
// for which every conflict means that it exists.
func hintedSingletonImport(err error, id string) error {
	if !isConflict(err) {
		return err
	}
	return fmt.Errorf("%w; import %s if nothing else manages it, or add a moved block if this block has a new name; after an import, takeover = true applies to the next change", err, id)
}

func checkSettingID(id, wanted string) error {
	if wanted != id {
		return fmt.Errorf("there is only one, with the ID %s, not %q", id, wanted)
	}
	return nil
}
