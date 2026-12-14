# Production migration rehearsal — 16 November 2026

This records a local rehearsal, not a production deployment or an executable
production runbook. The production and test PocketBase backup archives were
restored into separate private directories. A further copy of production was
used for migration; the original archives and restored originals were not
modified. No production service was contacted or changed.

## Findings

- Both source databases and the migrated copy passed SQLite integrity checks.
- Production had 32 users and 913 answer records. All remained identical at
  the database-record level after the rehearsal. Of the answers, 151 already
  had an empty user field; the study owner confirmed that these are expected
  historical or test records. They were retained unchanged.
- All six existing questionnaire IDs, 86 question IDs and 23 option-set IDs
  remained present. The follow-up adds one questionnaire, 18 question/section
  records and seven option sets. All stored question keys, including composite
  follow-up keys, resolved by ID in the migrated database.
- One existing smoking option has a spelling correction. Nine historical
  answers use the former text; their stored values remain unchanged. The web
  client includes compatibility handling for the old wording. Verify historical
  displays and exports before production release.
- Based on the backup and 16 November 2026, 13 users appeared eligible for a
  three-month invitation. This is a point-in-time estimate, not a send preview;
  recalculate immediately before enabling production delivery.

## Rehearsed sequence

1. The unmodified application migration failed because production already has
   `resourceCollection.visible_on_questions_and_answers` under a different
   field ID. Production also has `sort` under a different field ID. A temporary
   backend copy was adjusted to reuse both fields by name; migrations then ran.
   These adjustments have **not** been implemented or tested in the repository
   as a production migration.
2. In the isolated copy only, the test-only questionnaire tool prepared the
   reviewed definitions, with unresolved help temporarily deferred. It is not
   a production importer and must not be pointed at the production database.
3. The resource plan initially found 33 blocking issues, largely due to old
   production-only resource collections and their references. As an experiment,
   11 legacy collections were marked archived in the copied database and one
   welcome collection's membership was reconciled to test. These changes used
   direct SQLite on the disposable copy and are not a safe production procedure.
   A production implementation must explicitly validate all inbound references,
   use supported record operations, and review its target-specific plan.
4. The resulting resource plan had 61 operations and no blocking issues; it was
   applied and its receipt verified. The strict questionnaire import then
   resolved help relations, imported the follow-up and bound it in study settings.
   FAQ card illustrations were seeded. A repeat resource plan and both repeated
   questionnaire imports reported zero changes. Seventeen nonblocking source
   issues remained: 11 editorial comments and six video placeholders.
5. A separate copy of the migrated database was served locally with schedulers
   disabled and SMS sending hard-disabled. A synthetic test account could read
   settings and the follow-up form, submit a text answer and read back the same
   participant, questionnaire, question and answer. The temporary test login
   needed a synthetic phone number because the production user schema enforces
   phone-number uniqueness. No real participant was used for the submission.

The repository backend tests and 99 frontend unit tests passed. A complete
browser journey, a before/after historical export comparison, provider delivery,
and a real production deployment were not tested.

## Before production

Implement and test the schema compatibility fix and a production-safe,
repeatable questionnaire and resource reconciliation workflow. Rehearse it
from a fresh backup, including resource references, historical answers and
exports, and a full browser flow. Confirm production URLs and disabled public
test login. Recalculate the eligible follow-up count. During the maintenance
window take and verify a fresh full backup, stop writes, perform the reviewed
procedure, verify the results and only then reopen the app. A rollback after
reopening must preserve any answers accepted since that backup.

The restored backups, copied backend and detailed import plans are held in the
private `PRE-RT/deployment-rehearsal-20261116` application-support directory.
They contain sensitive study data and must not be committed to the repository.
