-- 023: buffer_size is the size of one SMS (TP-UD with its header), and an SMS
-- holds 140 bytes (TS 23.040 9.2.3.24). The default of 180 made one SMS of a
-- command packet of 138 to 177 bytes, which no network can deliver.
UPDATE profiles SET buffer_size = 140 WHERE buffer_size > 140;
UPDATE profiles SET buffer_size = 9 WHERE buffer_size < 9;
ALTER TABLE profiles
    ALTER COLUMN buffer_size SET DEFAULT 140,
    ADD CONSTRAINT profiles_buffer_size_check CHECK (buffer_size BETWEEN 9 AND 140);
