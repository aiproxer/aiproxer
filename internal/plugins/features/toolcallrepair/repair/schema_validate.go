package repair

import (
	"context"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

func ValidateArgsAgainstSchema(argsJSON []byte, schema jsoncodec.RawMessage) error {
	return ValidateArgsAgainstSchemaWithContext(context.Background(), argsJSON, schema)
}

func ValidateArgsAgainstSchemaWithContext(ctx context.Context, argsJSON []byte, schema jsoncodec.RawMessage) error {
	compiled, err := packageSchemaCache().GetOrCompileWithContext(ctx, schema)
	if err != nil {
		return err
	}
	return compiled.ValidateWithContext(ctx, argsJSON)
}
