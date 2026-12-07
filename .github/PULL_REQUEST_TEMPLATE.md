<!-- Required: pick exactly one Change Mode (enforced by tools/ci pr-gate) -->
Mode: spec

## What & Why
<!-- Concise explanation of the unit of change -->

## Affected Spec Clauses
<!-- List relevant [AREA-NNN] clause IDs from specs/ (or "None" for chore/refactor) -->
-

## Verification
- [ ] `./scripts/check` passes locally
- [ ] `go run ./tools/ci pr-gate --mode=<mode> --base=origin/main` passes locally
