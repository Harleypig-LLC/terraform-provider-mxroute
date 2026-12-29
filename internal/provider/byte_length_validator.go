package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework-validators/helpers/validatordiag"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
)

var _ validator.String = byteLengthValidator{}

// byteLengthValidator checks that a string is minBytes to maxBytes long in
// UTF-8. stringvalidator.LengthBetween counts the same way, but its message
// gives no unit, so a reader whose value has multi-byte characters would see a
// length that does not match the characters they count.
type byteLengthValidator struct {
	minBytes, maxBytes int
}

func (v byteLengthValidator) Description(_ context.Context) string {
	return fmt.Sprintf("must be %d to %d bytes long in UTF-8", v.minBytes, v.maxBytes)
}

func (v byteLengthValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (v byteLengthValidator) ValidateString(ctx context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}

	// The message carries the length only: the value may be a password.
	if n := len(req.ConfigValue.ValueString()); n < v.minBytes || n > v.maxBytes {
		resp.Diagnostics.Append(validatordiag.InvalidAttributeValueLengthDiagnostic(
			req.Path,
			v.Description(ctx),
			fmt.Sprintf("%d bytes", n),
		))
	}
}
