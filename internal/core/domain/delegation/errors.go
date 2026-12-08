package delegation

import "errors"

var (
	ErrDelegationNotFound = errors.New("delegation not found")
	ErrInvalidArgs        = errors.New("invalid arguments")
	ErrDomainClash        = errors.New("outpoint is already watched on the other chain")
	ErrStreamOnly         = errors.New(
		"a template with a trigger is run by a stream, not registered by clients",
	)
	ErrNoSealingKey         = errors.New("template secrets need a sealing key")
	ErrBatchCosignerKeyLeaf = errors.New("a template leaf may not name the batch cosigner key")
	ErrBlocked              = errors.New(
		"an operator cancelled this delegation: registering it again needs the operator to resume it",
	)
	ErrSignerDeprecated = errors.New(
		"the contract is built on a signer key arkd deprecated, past its cutoff",
	)
	ErrNoSigner        = errors.New("no signer key of arkd locks the delegation's inputs")
	ErrCapReached      = errors.New("cap reached")
	ErrNotActive       = errors.New("delegation is not active")
	ErrNotCancelled    = errors.New("delegation is not cancelled")
	ErrIneligible      = errors.New("the streamed output is not locked by the template")
	ErrNotStream       = errors.New("template has no trigger")
	ErrStreamNotFound  = errors.New("stream not found")
	ErrAttemptNotFound = errors.New("attempt not found")
	errAttemptState    = errors.New("attempt is not in that state")
	errNotOwned        = errors.New("coin is not the delegation's")
)
