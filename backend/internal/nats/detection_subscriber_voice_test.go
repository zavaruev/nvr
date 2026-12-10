package nats

import "testing"

func TestVoiceEmbeddingParsesJSONNumbers(t *testing.T) {
	meta := map[string]any{"voice_embedding": []any{0.5, 1.0, -0.25}}
	emb := voiceEmbedding(meta)
	if len(emb) != 3 || emb[0] != 0.5 || emb[2] != -0.25 {
		t.Fatalf("вектор из JSON разобран неверно: %v", emb)
	}
}

func TestVoiceEmbeddingIgnoresOtherMetadata(t *testing.T) {
	// После подписи вектора в metadata не остаётся -- разбор должен
	// молча вернуть nil, а не паниковать на чужих полях.
	if emb := voiceEmbedding(map[string]any{"scores": map[string]any{"speech": 0.9}}); emb != nil {
		t.Fatalf("чужие метаданные не вектор: %v", emb)
	}
	if emb := voiceEmbedding(nil); emb != nil {
		t.Fatalf("nil metadata не вектор: %v", emb)
	}
}
