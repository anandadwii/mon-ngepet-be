# mon-ngepet-be

Go API for the mon-ngepet web dashboard (monitoring and control for the SMC alert bots).

- Spec (single source of truth): `docs/specs/2026-11-27-web-dashboard-design.md` in the
  `trading-analysis` repo (copy in `../docs/specs/`).
- Contract: [`openapi.yaml`](openapi.yaml). Tagged `contract-v1` after owner review; later
  changes get a new tag and the FE regenerates its types from it.
- This repo never runs DDL. All migrations live in `trading-analysis/db/migrations/`.
