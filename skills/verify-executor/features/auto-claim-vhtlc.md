# Automatic VHTLC claims via streaming templates

## Sub-features

Automatic discovery and child delegations, receiver payment, template-bound secrets and sealed
payment terms.

## How to get to it (user POV)

Fund a matching VHTLC with the sealed secret packet in the transaction. The configured claim
stream discovers it and creates the claim delegation without a separate wallet registration.

## Driving it with the Go harness

```bash
skills/verify-executor/scripts/verify.sh e2e '^TestStreamClaim$'
```

Read `test/e2e/swap_test.go`. The test registers the stream of the fixture
`pkg/template/testdata/claim.json`, which no daemon starts by itself. The stream must discover the
funding transaction and spawn its own child delegation without a separate wallet registration. It
must pay the receiver 10,000 sats, expose the expected preimage and record one succeeded attempt.

For sealing or covenant changes:

```bash
skills/verify-executor/scripts/verify.sh e2e \
  '^(TestStreamClaimRefusesASecretSealedToAnotherTemplate|TestStreamClaimEnforcesTheSealedTerms)$'
```

A secret sealed to a different template leaves funding unspent and pays nothing; a valid control
must still succeed. Sealed amount and receiver violations likewise leave their funding unspent.

Without the regtest stack, the same binding is checked against stand-ins and in the engine:

```bash
skills/verify-executor/scripts/verify.sh daemon '^TestStreamKeepsThePreimageFromADecoy$'
(cd pkg/template && go test -run '^TestNonInteractiveClaimTerms$' ./internal/version/v1/)
```

A decoy carrying honest sealed terms but paying another receiver, or less than the amount sealed,
must get no claim built, must leave the `claim` template active whatever
`EXECUTOR_TEMPLATE_MAX_FAILURES` is, and a control funding must still be claimed.

## The delegated claim of an HTLC

The defaults `htlc` and `htlc_onchain` are not streams: the receiver registers a delegation with the
terms of the HTLC and its preimage sealed to the template, and arkd's signer runs the covenant.

```bash
skills/verify-executor/scripts/verify.sh e2e '^TestDefault(Onchain)?HTLCClaim'
```

Read `test/e2e/swap_test.go`. The claim must pay the receiver the 10,000 sats funded, expose the
preimage and record one succeeded attempt. A coin below `min_claim_sat`, or one funded without the
asset its `min_asset_amount` asks for, must stay unspent and leave the template active with
`EXECUTOR_TEMPLATE_MAX_FAILURES` at 1, and a control lockup must still be claimed. A lockup holding
an asset must pay the receiver the asset with the sats. The same contract locked onchain is claimed
by `htlc_onchain` after one confirmation: arkd broadcasts a payout of the coin less a fee of at most
`claim_fee_cap_sat`.

Without the regtest stack, the claims are checked against stand-ins, and the covenants in the
engine. An onchain coin below `min_claim_sat` plus `claim_fee_cap_sat`, or one locked with a
`min_asset_amount`, must get no claim built and leave `htlc_onchain` active:

```bash
skills/verify-executor/scripts/verify.sh daemon '^TestDefault(Onchain)?HTLCClaim'
(cd pkg/template && go test -run '^TestHTLC' ./internal/version/v1/)
```

## Gotchas

The `claim` fixture seals terms, not a bare preimage: the preimage, the receiver program and the
least amount. Use the packet/sealing helpers rather than fabricated
preimages or directly inserted child rows. Keep test secrets in local evidence only.
