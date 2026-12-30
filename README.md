# executord

Alpha software: use at your own risk.

`executord` renews Arkade VTXOs and boards bitcoin while their owner is offline. A wallet registers
a delegation on the addresses of its template inputs; every spend is co-signed only if it satisfies
the template's covenant, by arkd's signer.

The default templates are registered at startup: `renew`, `board` (non-interactive boarding), `htlc`
and `htlc_onchain` (the receiver's claim of an HTLC, virtual or onchain), and `collab_exit` (a
non-interactive collaborative exit to a segwit address).

## Emulation

arkd's signer runs the covenant of every spend and cosigns it, with the key the spent leaves name.

- `<OPERATOR_KEY:fn>` is arkd's signer key tweaked by the arkade script of `fn`: arkd's signer
  runs the covenant and signs, which needs an arkd whose signer emulates. A leaf may name it alone
  (`<OPERATOR_KEY:fn> OP_CHECKSIG`), as the defaults in [`templates/`](templates) do, or next to
  the plain key `<OPERATOR_KEY>`, which `<SERVER_KEY>` also names. These are the names the Arkade
  compiler emits. arkd broadcasts the onchain transactions it cosigns, and cosigns only the
  collaborative leaves of a confirmed output, not an exit (`OP_CHECKSEQUENCEVERIFY`) leaf. A
  contract with several covenants reveals the hashes of those a spend does not run in each input's
  `ArkadeTweakField`, so that arkd accepts its whole taptree. The field holds 16 hashes: a template
  spending a contract with more covenants than that besides the one it runs is refused.
- `<EMULATOR_KEY:fn>` is the key of the retired standalone
  [emulator](https://github.com/arkade-os/emulator) tweaked the same way. arkd's signer holds that
  key as a deprecated key and signs the leaves naming it, which name `<OPERATOR_KEY>` next to it
  when virtual or proof, as the contracts in [`templates/emulator/`](templates/emulator) do. The
  daemon no longer registers those templates at startup: an instance that registered them keeps
  them and their delegations, and nothing new is built on that key: a new delegation is always
  built on arkd's current signer key.

A delegation whose spent leaves name both tweaked keys is refused. The two sets of contracts have
different addresses: a wallet moves to the leaves naming arkd's own key by registering a delegation
of the new template and spending its coins to the new address, while its old delegations keep
renewing as long as arkd's signer holds the emulator's key. `htlc` and `htlc_onchain` spend the
`nonInteractiveClaim` leaf of an HTLC locked as a VTXO or as a bitcoin output. The receiver
registers a delegation with the terms of the HTLC and its preimage sealed to the daemon's sealing
key and the template id, and the daemon claims the coin to `receiver_program` once it is funded,
onchain after one confirmation and for a fee of at most `claim_fee_cap_sat`. They leave alone a
coin arkd would refuse to claim: one below `min_claim_sat` or holding less than `min_asset_amount`
of the asset, and onchain one below `min_claim_sat` plus `claim_fee_cap_sat` or locked with a
`min_asset_amount`.

### Register an exact Bitcoin claim

For exact payouts, register the two documents from the TypeScript SDK on the private admin
port before accepting delegations. Send each document as the JSON string field `document`,
and check the returned id before continuing.

1. POST `packages/sdk/src/script/contracts/unified-htlc-v2.json` to `/v1/artifact` and expect
   `5c51bd7834e8cf2fa08609646d875ff004a0d1c7ccce14c8a4de6aa6cb50935b`.
2. POST `packages/sdk/src/script/executor/unified_onchain_claim_v2.json` to `/v1/template` and
   expect `e3fd7b06a1e4e71b75bdb4a04a3a22895d96ec1234fc2921d3228df6bf7cfd01`.

The registered template pays `min_claim_sat` to the full `receiver_script`.
The contract commits to `receiver_version` and `receiver_program` together. Supply the witness
version and program for P2WPKH, P2WSH or P2TR, or -1 and SHA256 of the entire script for P2PKH or
P2SH. Fund exactly `min_claim_sat + claim_fee_cap_sat` and set `min_asset_amount` to zero.
This template opts into `fees.exact`, which spends the full positive fee budget as a miner fee
even when the estimate is lower. A higher estimate prevents the claim. Only onchain templates
can opt in. Existing delegations keep their original fee and payout rules.

## Compiler artifacts

An artifact the [Arkade compiler](https://github.com/arkade-os/compiler) writes registers as it
is: `POST /v1/artifact` takes the JSON `arkadec` produces. The compiler names arkd's signer key
only. The default contracts are compiled from the `.ark` sources in
[`templates/artifacts/`](templates/artifacts): `make artifacts` compiles them again with
`arkadec` 0.3. The defaults of `arkadec` 0.2, in
[`templates/compiler-0.2/`](templates/compiler-0.2), are registered too, under their own ids:
`renew` and `board` at the same addresses, `htlc`, `htlc_onchain` and `collab_exit` at an address
per compiler.

- `<OPERATOR_EXIT_DELAY>`, the `operatorExitDelay` of a contract, is arkd's unilateral exit delay,
  read from arkd at startup: it is part of the address, like arkd's signer key.
- `<CONTRACT:Name(<a>,<b>)>`, the program of a contract instantiated with `new Name(a, b)`, is an
  argument of the contract besides its constructor. A template gives it under the placeholder
  without its outer brackets, as a `bytes32` or as the program of one of its outputs:
  `"CONTRACT:SingleSig(<receiver>)": {"program": "payout"}`.
- A `ScriptPubKey` named `to` is given as `to.program` and `to.version`.

## Run

```sh
make regtest-up   # nigiri, arkd, postgres
make run          # UI on http://localhost:7081/
make test         # unit tests
make test-e2e     # end-to-end tests on the regtest stack
make regtest-down
```

In production use `ghcr.io/arkade-os/executor` with the variables below, and back up the batch
cosigner and sealing keys.

- Port 7080 is the public API ([service.proto](api-spec/protobuf/executor/v1/service.proto)).
- Port 7081 is the admin API and UI. It has no authentication, listens on every interface and
  speaks plain HTTP: keep it private, reachable only through a proxy that authenticates its
  clients and terminates TLS.

Artifacts and templates are registered on the admin port (`POST /v1/artifact`,
`POST /v1/template`). The public port only reads them, unless `EXECUTOR_PUBLIC_REGISTRY` is `true`.
An artifact that differs from a registered one only by names, those of its contract, functions,
inputs, structs or fields, is refused with `ALREADY_EXISTS` (HTTP 409) and the stored artifact's
id: the compiler's `codeHash`, which the daemon recomputes, does not cover names. So whoever
registers a contract first chooses its names; with a public registry, anyone can. To compute it,
a new artifact names no constructor input after a key (`OPERATOR_KEY`, `SERVER_KEY`...) and pins
every contract a `<CONTRACT:Name(...)>` instantiates in `contracts`, as `arkadec` writes it.

On both ports, a REST request other than `GET` or `DELETE` carries
`Content-Type: application/json`.

## Configuration

| Variable | | Default |
|---|---|---|
| `EXECUTOR_ARK_URL` | arkd gRPC address | required |
| `EXECUTOR_ELECTRUM_URL` | Electrum server, `tcp://host:port` or `ssl://host:port` | required |
| `EXECUTOR_DATABASE_URL` | postgres DSN | required |
| `EXECUTOR_BATCH_COSIGNER_KEY` | private key cosigning arkd's vtxo trees, 32 bytes hex | required |
| `EXECUTOR_SEALING_KEY` | ECIES private key template secrets are sealed to, 32 bytes hex | required |
| `EXECUTOR_PORT` | public API port | `7080` |
| `EXECUTOR_ADMIN_PORT` | admin API and UI port, different from `PORT` | `7081` |
| `EXECUTOR_DEFAULT_TEMPLATES` | register the default templates at startup | `true` |
| `EXECUTOR_PUBLIC_REGISTRY` | let the public port register artifacts and templates | `false` |
| `EXECUTOR_MAX_ARTIFACTS` | cap on registered artifacts; `0` disables | `1000` |
| `EXECUTOR_MAX_TEMPLATES` | cap on registered templates; `0` disables | `1000` |
| `EXECUTOR_MAX_DOCUMENT_BYTES` | size limit of an artifact or template document, a request holding 1 MiB at most; `0` disables | `1048576` |
| `EXECUTOR_PUBLIC_RATE_LIMIT` | requests per second per client address on the public port; `0` disables | `5` |
| `EXECUTOR_MIN_DELEGATION_EXPIRY` | minimum lead of a delegation's expiry | `24h` |
| `EXECUTOR_EXPIRY_INTERVAL` | how often delegations past their expiry are marked | `1m` |
| `EXECUTOR_OFFCHAIN_CONCURRENCY` | offchain attempts in flight at once | `8` |
| `EXECUTOR_ATTEMPT_TIMEOUT` | time to build and sign an offchain attempt | `1m` |
| `EXECUTOR_RETRY_DELAY` | wait before the coins of a failed attempt are retried | `1m` |
| `EXECUTOR_INTENTS_PER_BATCH` | intents arkd takes per batch | `128` |
| `EXECUTOR_INTENT_TIMEOUT` | wait before an intent no batch selected is queued again | `5m` |
| `EXECUTOR_MIN_BATCH_EXPIRY` | shortest batch expiry accepted by executor, a block counting as 10 minutes; `0` disables | `512s` |
| `EXECUTOR_BAN_DURATION` | how long the coins of an intent a batch failed on stay out of the queue | `5m` |
| `EXECUTOR_LANDING_WINDOW` | after a restart or lost batch events, how long an attempt waits to see its coins spent | `5m` |
| `EXECUTOR_RESERVE` | latest a coin enters a batch before its vtxo expires; at least twice `INTENT_TIMEOUT` | `15m` |
| `EXECUTOR_TEMPLATE_MAX_FAILURES` | consecutive failed attempts that disable a template | `10` |
| `EXECUTOR_LOOP_STALL` | how long the loop may stay silent past a due time before `/healthz` fails | `2m` |
| `EXECUTOR_MAX_DELEGATIONS` | cap on active client delegations; `0` disables | `500000` |
| `EXECUTOR_MAX_STREAM_CHILDREN` | cap on active delegations spawned by streams; `0` disables | `10000` |
| `EXECUTOR_MAX_VARIABLES_BYTES` | size limit of one client delegation's variables; `0` disables | `4096` |
| `EXECUTOR_IDLE_DELEGATION_EXPIRY` | when a client delegation that never held a coin expires; `0` disables | `168h` |
| `EXECUTOR_EVICT_IDLE_AFTER` | at the cap, age from which such a delegation is deleted to make room; `0` disables | `1h` |
| `EXECUTOR_PRUNE_AFTER` | how long after expiry a spawned or never-funded delegation is deleted | `720h` |
| `EXECUTOR_LOG_LEVEL` | logrus level | `4` |

## Behavior

- **Batching.** A coin's deadline is the later of its due time and its expiry minus `RESERVE`.
  Renewals due by the earliest deadline share one batch, split over consecutive batches above
  `INTENTS_PER_BATCH`. A coin whose template schedules it otherwise than before its expiry, such as
  a `collab_exit` payment, goes in the next batch. A boarding coin is registered as soon as its
  deposit has the confirmations its template asks for. `GET /v1/admin/status` shows the queue, the
  planned batches and the coins forecast to miss their deadline.
- **Batch checks.** Before it cosigns a batch, the daemon checks that arkd's tree pays every
  output it registered, with its assets, in leaves its batch cosigner key signs from the root
  down, and that the commitment transaction pays the onchain outputs. A batch whose intents of ours
  only pay onchain has no tree to sign: that check runs on the finalization's commitment
  transaction, before any forfeit. It does not join a batch
  whose expiry is below `MIN_BATCH_EXPIRY`: the intents are queued again.
- **Caps.** A registration that meets a full cap first makes room among the delegations serving no
  coin, and is refused only when none qualifies. A delegation holding an unspent coin is never
  removed this way.
- **Failing templates.** A template refused `TEMPLATE_MAX_FAILURES` times in a row is disabled; a
  success resets the count. Coins arkd refuses for their state do not count, nor do coins that
  fees or dust leave unspendable, nor coins the template finds ineligible (one wallet's coins
  cannot disable a template for the others).
- **Lost batch events.** The daemon resubscribes to arkd with a backoff of up to thirty seconds.
- **Electrum limits.** A reply above 64 MiB, or more than 32 MiB of notifications waiting, drops
  the connection: the daemon reconnects and lists its scripts again.

## Streams

A template with a `trigger` is registered by the operator as a stream (admin `RegisterStream`,
`ListStreams`, `CancelStream`), not by clients. For every arkd transaction whose extension holds
the trigger's packet, the daemon captures the trigger's variables, checks that the template locks
the output and spawns a delegation that expires after `expires_after_seconds`.
