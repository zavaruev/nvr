ALTER TABLE audio_settings
    DROP COLUMN IF EXISTS voice_gateway_enabled,
    DROP COLUMN IF EXISTS voice_gateway_settings;
