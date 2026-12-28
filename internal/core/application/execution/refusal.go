package execution

import (
	"context"
	"errors"
	"slices"
	"strings"

	arkv1 "github.com/arkade-os/arkd/api-spec/protobuf/gen/ark/v1"
	"github.com/arkade-os/executor/internal/core/domain/execution"
	"github.com/arkade-os/executor/pkg/template"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var errRefused = errors.New("refused")

type refused struct{ error }

func (r refused) Unwrap() error      { return r.error }
func (refused) Is(target error) bool { return target == errRefused }

func refusal(ctx context.Context, err error) error {
	if ctx.Err() != nil || strings.Contains(err.Error(), "duplicated offchain tx") {
		return err
	}
	switch status.Code(err) {
	case codes.InvalidArgument,
		codes.FailedPrecondition,
		codes.NotFound,
		codes.AlreadyExists,
		codes.OutOfRange:
		return refused{err}
	}
	return err
}

func rotates(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	return errors.Is(err, template.ErrUnaffordable) || errors.Is(err, template.ErrIneligible) ||
		errors.Is(err, execution.ErrBadTx) || errors.Is(err, errRefused)
}

func chargesTemplate(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, template.ErrUnaffordable) || refusesCoins(err) {
		return false
	}
	return errors.Is(err, execution.ErrBadTx) || errors.Is(err, errRefused)
}

// The emulator relays the status details of the refusals arkd gives it.
func refusesCoins(err error) bool {
	coinStates := []string{
		"VTXO_ALREADY_REGISTERED", "VTXO_ALREADY_SPENT", "VTXO_ALREADY_UNROLLED",
		"VTXO_RECOVERABLE", "VTXO_BANNED", "VTXO_NOT_FOUND", "AMOUNT_TOO_HIGH", "AMOUNT_TOO_LOW",
	}
	st, _ := status.FromError(err)
	for _, detail := range st.Details() {
		if d, ok := detail.(*arkv1.ErrorDetails); ok && slices.Contains(coinStates, d.GetName()) {
			return true
		}
	}
	return false
}
