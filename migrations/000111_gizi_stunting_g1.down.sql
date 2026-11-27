BEGIN;
DROP TABLE IF EXISTS clinical.person_environment_context;
DROP TABLE IF EXISTS ref.nutrition_followup_rule;
DROP INDEX IF EXISTS idx_nutrition_episode_care_episode;
ALTER TABLE clinical.nutrition_episode DROP COLUMN IF EXISTS care_episode_id;
DELETE FROM operations.care_episode WHERE kind = 'gizi';
ALTER TABLE operations.care_episode DROP CONSTRAINT IF EXISTS care_episode_kind_check;
ALTER TABLE operations.care_episode
  ADD CONSTRAINT care_episode_kind_check CHECK (kind IN ('kehamilan'));
COMMIT;
