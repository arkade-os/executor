# VHTLC templates

Templates that settle the compiler's `examples/htlc/vhtlc.ark` while its parties are offline. One
artifact serves a virtual output and an L1 output. They sit outside `templates/*.json`, so they are
not registered at startup; register `artifacts/vhtlc.json` and the templates you need on the admin
port.

| Template | Type | Spends | Pays | When |
|---|---|---|---|---|
| `claim.json` | virtual | `payReceiver` / `nonInteractiveClaim` | `receiver_program`, whole value and assets | immediately |
| `claim_batch.json` | proof | `payReceiver` / `nonInteractiveClaim` | `receiver_program` in a batch, at most `max_fee` less, and assets | immediately; reaches a swept or expiring VHTLC |
| `claim_onchain.json` | onchain | `payReceiver` / `nonInteractiveClaim` | `receiver_program` on L1, at most `max_fee` less | one confirmation of an L1 HTLC |
| `refund.json` | virtual | `paySender` / `nonInteractiveRefundWithoutReceiver` | `sender_program`, whole value and assets | `refund_locktime`, which arkd enforces |
| `refund_batch.json` | proof | `paySender` / `nonInteractiveRefundWithoutReceiver` | `sender_program` in a batch, at most `max_fee` less, and assets | `refund_locktime`; reaches a swept or expiring VHTLC |
| `refund_onchain.json` | onchain | `paySender` / `nonInteractiveRefundWithoutReceiver` | `sender_program` on L1, at most `max_fee` less | one confirmation of an L1 HTLC and `refund_locktime`, set as nLockTime |

The claim templates seal `preimage` and bind `preimageHash` to its HASH160, so a wrong preimage
derives another address and matches no coin. The refund templates take `preimage_hash` instead, as
the sender may not know the preimage.

Not covered, because the engine refuses them:

- `nonInteractiveRefund` needs the receiver's signature, which nobody injects.
- A refund of an L1 HTLC in a batch: arkd builds the commitment transaction with nLockTime 0, so
  a boarding input cannot spend a CLTV leaf. `refund_onchain.json` refunds it directly.

An L1 HTLC is claimed or refunded on L1; moving L1 funds into a virtual output is what the
non-interactive boarding templates (`templates/board.json`) do.

## The artifact

`artifacts/vhtlc.json` is the compiler's output, unmodified: each covenant leaf names the operator
key tweaked by its covenant, `<OPERATOR_KEY:fn>`, and the other leaves the plain `<OPERATOR_KEY>`.
Regenerate it from the compiler repository with:

```bash
arkadec examples/htlc/vhtlc.ark -o templates/htlc/artifacts/vhtlc.json
```

A new artifact has a new id: update `definition.artifact` in every template. The compiler's
metadata (`codeHash`, `source`, `updatedAt`...) does not change the id.

The VHTLC has two covenants, `payReceiver` and `paySender`. arkd accepts a leaf naming the operator
key tweaked by a covenant only when the spend's emulator packet runs that covenant or the input
reveals its hash in `ArkadeTweakField`, so every spend reveals the hash of the covenant it does not
run. That field exists only in the ark-lib of ArkLabsHQ/arkd master: until arkade-os/arkd has it,
`go.mod` and `pkg/template/go.mod` replace `github.com/arkade-os/arkd/pkg/ark-lib` with
`github.com/ArkLabsHQ/arkd/pkg/ark-lib`, a private repository, so building needs
`GOPRIVATE=github.com/ArkLabsHQ/*` and GitHub credentials.
