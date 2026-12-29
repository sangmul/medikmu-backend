-- Prescribing reference data (Phase 2 #23): the medicine formulary, compound agents and forms, and prescription
-- templates. GLOBAL tables: a documented exception to the tenant rule, they hold no patient or facility data and the API
-- only reads them. `medicines` is the one catalog shared with the patient app's /medicines (Phase 3). Templates owned
-- by a doctor carry facility_id and owner_user_id. Paediatric maximum doses come from the web seed and need a clinical
-- pharmacist's review before production. Additive.

CREATE TABLE medicines (
    code                 text    PRIMARY KEY CHECK (code ~ '^[A-Z0-9_]{1,40}$'),
    name                 text    NOT NULL CHECK (char_length(name) BETWEEN 1 AND 120),
    strength             text    CHECK (strength IS NULL OR char_length(strength) <= 80),
    medicine_group       text    NOT NULL CHECK (char_length(medicine_group) BETWEEN 1 AND 60),
    form                 text    NOT NULL CHECK (char_length(form) BETWEEN 1 AND 40),
    -- Lines sharing an active ingredient are duplicate therapy.
    active_ingredient    text    NOT NULL CHECK (char_length(active_ingredient) BETWEEN 1 AND 60),
    default_dose         text    NOT NULL,
    default_frequency    text    NOT NULL,
    default_doses_per_day smallint CHECK (default_doses_per_day IS NULL OR default_doses_per_day BETWEEN 1 AND 24),
    default_duration     text    NOT NULL,
    default_quantity     text    NOT NULL,
    default_instructions text    NOT NULL DEFAULT '',
    penicillin           boolean NOT NULL DEFAULT false,
    min_age_years        smallint CHECK (min_age_years IS NULL OR min_age_years BETWEEN 1 AND 120)
);
CREATE INDEX medicines_name_idx ON medicines (lower(name));

CREATE TABLE compound_forms (
    code                  text    PRIMARY KEY CHECK (code IN ('powder_packets', 'capsules', 'syrup_mix', 'ointment_or_cream')),
    label                 text    NOT NULL,
    unit                  text    NOT NULL,
    counted               boolean NOT NULL,
    topical               boolean NOT NULL,
    default_dose          text    NOT NULL,
    default_frequency     text    NOT NULL,
    default_duration      text    NOT NULL,
    default_quantity      text    NOT NULL,
    default_instructions  text    NOT NULL,
    sort_order            smallint NOT NULL
);

CREATE TABLE compound_agents (
    code               text    PRIMARY KEY CHECK (code ~ '^[A-Z0-9_]{1,40}$'),
    name               text    NOT NULL CHECK (char_length(name) BETWEEN 1 AND 80),
    agent_group        text    NOT NULL,
    topical            boolean NOT NULL DEFAULT false,
    max_mg_per_kg_day  numeric(8,2) CHECK (max_mg_per_kg_day IS NULL OR max_mg_per_kg_day > 0),
    typical_amount     text    NOT NULL,
    min_age_years      smallint CHECK (min_age_years IS NULL OR min_age_years BETWEEN 1 AND 120),
    penicillin         boolean NOT NULL DEFAULT false,
    sort_order         smallint NOT NULL
);

CREATE TABLE prescription_templates (
    id             text   PRIMARY KEY,
    scope          text   NOT NULL CHECK (scope IN ('global', 'doctor')),
    facility_id    uuid   REFERENCES facilities (id) ON DELETE CASCADE,
    owner_user_id  uuid   REFERENCES users (id) ON DELETE CASCADE,
    name           text   NOT NULL CHECK (char_length(name) BETWEEN 1 AND 80),
    description    text   NOT NULL DEFAULT '' CHECK (char_length(description) <= 200),
    medicine_codes text[] NOT NULL DEFAULT '{}',
    sort_order     smallint NOT NULL DEFAULT 0,
    CONSTRAINT prescription_templates_scope_chk CHECK ((scope = 'global') = (facility_id IS NULL AND owner_user_id IS NULL))
);
CREATE INDEX prescription_templates_owner_idx ON prescription_templates (facility_id, owner_user_id) WHERE scope = 'doctor';

-- "Frequently prescribed": the doctor's signed lines of a period.
CREATE INDEX prescriptions_doctor_signed_idx ON prescriptions (facility_id, doctor_user_id, signed_at) WHERE signed_at IS NOT NULL;

INSERT INTO medicines (code, name, strength, medicine_group, form, active_ingredient, default_dose, default_frequency, default_doses_per_day, default_duration, default_quantity, default_instructions, penicillin, min_age_years) VALUES
 ('PARACETAMOL_SYR_120', 'Paracetamol syrup', '120 mg / 5 mL', 'Pain and fever', 'syrup', 'paracetamol', '5 mL', '3 times a day, after meals', 3, '3 days', '1 bottle (60 mL)', 'Give only if fever is above 38 °C. Do not give more than 3 times in 24 hours.', false, NULL),
 ('CETIRIZINE_SYR_5', 'Cetirizine syrup', '5 mg / 5 mL', 'Antihistamine', 'syrup', 'cetirizine', '2.5 mL', 'Once a day, in the evening', 1, '5 days', '1 bottle (60 mL)', 'May cause drowsiness. Do not give together with other cold medicines.', false, 2),
 ('CETIRIZINE_TAB_10', 'Cetirizine tablet', '10 mg', 'Antihistamine', 'tablet', 'cetirizine', '1 tablet', 'Once a day', 1, '5 days', '5 tablets', 'Not suitable under 6 years.', false, 6),
 ('AMOXICILLIN_SYR_125', 'Amoxicillin syrup', '125 mg / 5 mL', 'Antibiotic', 'syrup', 'amoxicillin', '5 mL', '3 times a day', 3, '5 days', '1 bottle (60 mL)', 'Finish all doses.', true, NULL),
 ('ORS_SACHET', 'Oral rehydration salts', 'Sachet', 'Diarrhea', 'sachet', 'oral rehydration salts', '1 sachet in 200 mL water', 'After each loose stool', NULL, '2 days', '10 sachets', 'Give small sips often.', false, NULL),
 ('ZINC_TAB_20', 'Zinc tablet', '20 mg', 'Diarrhea', 'tablet', 'zinc', '½ tablet', 'Once a day', 1, '10 days', '5 tablets', 'Dissolve in a spoon of water.', false, NULL),
 ('SALBUTAMOL_INH_100', 'Salbutamol inhaler', '100 mcg / puff', 'Asthma', 'inhaler', 'salbutamol', '2 puffs', 'When wheezing', NULL, 'As needed', '1 inhaler', 'Use with a spacer.', false, NULL),
 ('SALINE_DROPS_09', 'Saline nasal drops', '0.9%', 'Cold', 'drops', 'sodium chloride', '2 drops each nostril', '3 times a day', 3, '5 days', '1 bottle', 'Use before feeding.', false, NULL),
 ('AMBROXOL_SYR_15', 'Ambroxol syrup', '15 mg / 5 mL', 'Cough', 'syrup', 'ambroxol', '2.5 mL', '3 times a day', 3, '5 days', '1 bottle', 'Give after meals.', false, 2);

INSERT INTO compound_forms (code, label, unit, counted, topical, default_dose, default_frequency, default_duration, default_quantity, default_instructions, sort_order) VALUES
 ('powder_packets', 'Powder packets', 'packet', true, false, '1 packet', '3 times a day, after meals', '3 days', '10 packets', 'Mix one packet with a little water or milk. Give after meals.', 1),
 ('capsules', 'Capsules', 'capsule', true, false, '1 capsule', '3 times a day, after meals', '3 days', '10 capsules', 'Swallow whole with water. Give after meals.', 2),
 ('syrup_mix', 'Syrup mix', 'dose', false, false, '5 mL', '3 times a day, after meals', '3 days', '60 mL', 'Shake well before use. Give after meals.', 3),
 ('ointment_or_cream', 'Ointment or cream', 'application', false, true, 'Thin layer', 'Twice a day', '7 days', '15 g', 'Apply a thin layer to the affected skin only. Wash hands after.', 4);

INSERT INTO compound_agents (code, name, agent_group, topical, max_mg_per_kg_day, typical_amount, min_age_years, penicillin, sort_order) VALUES
 ('PARACETAMOL', 'Paracetamol', 'Pain and fever', false, 60, '120', NULL, false, 1),
 ('AMBROXOL', 'Ambroxol', 'Cough', false, 1.6, '5', 2, false, 2),
 ('CTM', 'Chlorpheniramine (CTM)', 'Antihistamine', false, 0.4, '1', 2, false, 3),
 ('SALBUTAMOL_TAB', 'Salbutamol tablet', 'Asthma', false, 0.5, '0.5', 2, false, 4),
 ('DEXAMETHASONE', 'Dexamethasone', 'Steroid', false, 0.6, '0.5', NULL, false, 5),
 ('AMOXICILLIN', 'Amoxicillin', 'Antibiotic', false, 90, '150', NULL, true, 6),
 ('HYDROCORTISONE', 'Hydrocortisone', 'Steroid, skin', true, NULL, '1', NULL, false, 7),
 ('SALICYLIC_ACID', 'Salicylic acid', 'Skin', true, NULL, '2', NULL, false, 8),
 ('ZINC_OXIDE', 'Zinc oxide', 'Skin', true, NULL, '10', NULL, false, 9);

INSERT INTO prescription_templates (id, scope, name, description, medicine_codes, sort_order) VALUES
 ('global:fever-children', 'global', 'Fever in children', 'Paracetamol, fluids advice', ARRAY['PARACETAMOL_SYR_120'], 1),
 ('global:cough-cold', 'global', 'Cough and cold', 'Syrup, saline drops', ARRAY['AMBROXOL_SYR_15', 'SALINE_DROPS_09', 'PARACETAMOL_SYR_120'], 2),
 ('global:diarrhea', 'global', 'Diarrhea', 'Oral rehydration, zinc', ARRAY['ORS_SACHET', 'ZINC_TAB_20'], 3),
 ('global:blank', 'global', 'Blank prescription', 'Add each medicine yourself', ARRAY[]::text[], 4);
