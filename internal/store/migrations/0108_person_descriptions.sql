-- Person descriptions (internal/metapeople): the short plain-text description
-- the community catalogue has of a linked person ('' for none), read with their
-- portraits and served beside them by GET /people/profile. A person with only a
-- description has a row whose portraits are all ''. Derived, like the rest of the
-- table (0107).
--
-- fetched_at = 0 has the job's next run read every person again, so a server that
-- already holds their portraits doesn't wait up to a week for the descriptions.
-- The portraits stay as they are meanwhile.
ALTER TABLE meta_person_portraits ADD COLUMN description TEXT NOT NULL DEFAULT '';
UPDATE meta_person_portraits SET fetched_at = 0;
