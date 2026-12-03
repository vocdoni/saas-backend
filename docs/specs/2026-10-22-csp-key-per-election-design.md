# CSP key per election

Epic: vocdoni/saas-backend#769. Follows the design in
[Pau's comment](https://github.com/vocdoni/saas-backend/issues/769#issuecomment-6313755166); the
differences are listed at the end.

## Problem

Blind CSP verification is linear in the key, and every election's key is the CSP root plus a public
salt (`Q' = Q + salt·G`). One legitimate blind signature can be shifted offline to any other
election or weight: `s' = s + rx·h(m)·(salt₂ − salt₁)`.

## Keys

Derived from the existing CSP root key by hash, so no two keys have a public relation and nothing
new is stored. `seed` is the Mongo `_id` of the question (one question = one on-chain election).

```
dE = H("vocdoni/csp/v3/election-ecdsa", root || seed)   ECDSA election key, its pubkey is the census root
dB = H("vocdoni/csp/v3/election-blind", root || seed)   blind election key, its pubkey is the census root
dX = H("vocdoni/csp/v3/weight-key", dB || processId || u256be(w))   blind signing key for weight w
```

`processId` is the 32-byte on-chain election id (fixed length, so the concatenation is unambiguous;
other lengths are rejected). It keeps a question certified under two elections from sharing a `dX`.

`H` is keccak256 with a counter, retried until the result is a valid scalar. `dE` signs ECDSA
bundles. `dB` only signs weight certificates. `dX` only blind-signs.

## Weight certificate

The CSP blind-signs with `dX` for the voter's census weight and returns, with the signature:

```
weightKey   = X (pubkey of dX, 33 bytes)
certificate = eth personal-sign by dB of
              "vocdoni/csp/v3/weight-cert" || processId || u256be(w) || X
```

The certificate is deterministic and public. It cannot be confused with a bundle signature,
because the message is not a valid bundle encoding.

## Chain (vocdoni-sequencer)

Two new census origins, and each one accepts a single proof type:

| Origin | Proof type | The vote is valid if |
|---|---|---|
| `OFF_CHAIN_CA_V3_ECDSA` | `ECDSA` | the bundle signer is the census root |
| `OFF_CHAIN_CA_V3_BLIND` | `ECDSA_BLIND` | the certificate signer is the census root, over (this processId, bundle weight, X), and the blind signature verifies against X |

The chain never derives a key. New elections must have a valid 33-byte census root.

Legacy origins (`OFF_CHAIN_CA`, `OFF_CHAIN_CA_V2`):
- Votes on legacy elections keep verifying as today, until they end.
- A certificate on a legacy origin is ignored (their verification never reads it), so replayed past votes keep verifying.
- New legacy processes are rejected only by a separate contract step, after saas-backend publishes V3.

There is no fork height. vochain-sequencer is a single node and never re-executes past blocks, so
the rules apply from the deploy of the binary.

Proto (dvote-protobuf 1.20.0): the two origins, plus
`ProofCA.weightCertificate = CAWeightCertificate{weightKey, signature}`.

## saas-backend

- **Publish:** each question gets its own census root (`dE` or `dB`) and origin V3. Both are
  stored on the question.
- **Signing scheme by the question's stored origin:**
  - V3 uses the keys above.
  - An empty origin means a question published before this change, signed exactly as today with
    salts.
  - Existing questions are not migrated.
- **Sign responses** carry `proofType`, and for blind also `weightKey` and `weightCertificate`, so
  clients don't need to know the origin.
- **Gate:** every request that arms or consumes a CSP signature (sign, sign-batch, blind-point,
  blind-sign) declares `proofTypes`. A V3 question is signed only when it lists `ECDSA` (V3_ECDSA)
  or `ECDSA_BLIND` (V3_BLIND); otherwise it is refused before any nonce is armed, address pinned or
  slot consumed (`proof_type_unsupported` inline, or 400 with code 40803 on the single sign). An
  older client would build a legacy proof the chain rejects after the voter's signature is spent.
- **Refused before spending:** a nil weight is signed as 1; an empty, zero or >32-byte weight
  (`invalid_weight`), and a question with no id, an unknown origin or a census root its derived key
  does not match (`election_misconfigured`, 50009 on the single sign), are refused before any nonce
  is armed, address pinned or slot consumed.
- **#779 is folded in:** we keep its per-question origin and drop its switch of ECDSA to V2.
- **Publish is idempotent per question.** Keys depend only on root and `_id`, so retries reproduce
  them. An orphan election from a lost ack is adopted by its recorded tx hash, and takes its origin
  and root from that tx's `PublishTx` record.

## Clients

The integrator-sdk builds every vote from the CSP sign result, which is required (a major release):
it takes the proof type and certificate from it, and declares `proofTypes` on every sign request. A result without `proofType` comes from a saas that
predates it and signs only legacy elections, so the signature length picks the salted type (65 bytes
plain, 96 blind); one release votes against both.
vocdoni-sdk uses the returned `proofType` and falls back to the salted types without it. vocdoni-app
and the Decidim booth bump packages; Decidim passes the whole sign result.

## Rollout

Legacy elections keep working until they end. Per environment, each step with the owner's OK:

1. **Chain:** proto 1.20.0 and vocdoni-sequencer#13 (accepts V3, still accepts new legacy
   processes, and logs and counts each new legacy CSP election by creator).
2. **Clients:** the integrator-sdk major (it votes against saas with or without `proofType`),
   vocdoni-sdk#463, vocdoni-app, the Decidim booth, saas-integrator-demo and explorer-ng (shows
   V3_BLIND as anonymous).
3. **saas-backend (#796):** sign by origin, the gate, V3 publish. `VOCDONI_DISABLE_BLINDCSP` and
   `DISABLE_ANONYMOUS_VOTING` are environment configuration removed at the promotion that deploys
   it; the code keeps the switch.
4. **Contract (#797):** remove the salted signers once no legacy CSP election is open.

saas-backend deploys after the chain step: an older sequencer rejects V3 publishes at CheckTx, and
the publish job retries. saas-backend is forward-only once V3 elections exist: an older saas signs V3 questions as legacy
and spends voters' signatures, so problems are fixed forward.

Rejecting new legacy processes in the sequencer (#187) belongs to a separate epic, with V3 creation
in vocdoni-sdk, and waits until the count of step 1 shows nobody needs them.

## Security

- **Across elections and weights:** keys are independent hash outputs, the certificate binds
  processId and weight, and the origin fixes the proof type. This blocks the #769 shift.
- **Open legacy elections** keep the #769 weakness until they end (accepted).
- **ROS:** voters sharing one `dX` (same election and weight) who collude with concurrent signing
  sessions can forge one extra ballot at that weight. With about 256 concurrent sessions the
  polynomial ROS attack (Benhamouda et al. 2020) makes this practical. This is the same as with
  today's V2, and it cannot cross elections or weights. It is a property of the blind scheme; if
  we want to mitigate it, we would do it separately.
- **Weight encodings:** leading zeros map to the same integer, which the certificate binds.
- **Key leaks:** a leaked `dB`/`dX` exposes one election; a leaked root exposes all of them, as
  today.

## Differences from Pau's comment

| Pau | Here | Why |
|---|---|---|
| vocdoni-node | vocdoni-sequencer | LTS runs on the sequencer |
| Fork height in `config/forks.go` | none | single node, no replay; the deploy is the switch |
| Chain-side salting goes away | kept for open legacy elections only | soft transition; removed by #797 |
| Separate key for ECDSA | separate derived key (`dE`), same root secret | no new secret to store; a leaked root exposes all, as today |
| Proof type must match the origin | two origins (`V3_ECDSA`, `V3_BLIND`) | the rule is per origin, and the processIDs differ |
