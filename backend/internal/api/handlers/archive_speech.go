package handlers

import (
	"context"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
)

// Речь как источник находок в архиве.
//
// Распознанные фразы живут отдельно от кадров (audio_events), поэтому поиск
// по ним идёт своим запросом и его результаты подмешиваются к найденным
// кадрам. Для оператора разницы нет: он написал «кролик» — и видит момент,
// когда это слово прозвучало, с записью и звуком.

// speechStopWords — слова вопроса и предлоги, которых в сказанной фразе
// заведомо нет. Требовать их совпадения — значит не найти ничего на вопрос
// «кто говорил про кролика».
var speechStopWords = map[string]bool{
	"что": true, "кто": true, "кого": true, "кому": true, "где": true,
	"когда": true, "куда": true, "откуда": true, "как": true, "какой": true,
	"какая": true, "какие": true, "какое": true, "каких": true, "чем": true,
	"чего": true, "чём": true, "про": true, "при": true, "для": true,
	"или": true, "если": true, "был": true, "была": true, "было": true,
	"были": true, "бывает": true, "есть": true, "это": true, "этот": true,
	"эта": true, "эти": true, "тот": true, "мне": true, "нам": true,
	"там": true, "тут": true, "его": true, "она": true, "они": true,
	"оно": true, "нет": true, "на": true, "в": true, "во": true, "с": true,
	"со": true, "к": true, "по": true, "за": true, "от": true, "до": true,
	"из": true, "у": true, "о": true, "об": true, "а": true, "и": true,
	"но": true, "не": true, "да": true, "же": true, "ли": true, "бы": true,
	"сказал": true, "сказала": true, "сказали": true, "говорил": true,
	"говорила": true, "говорили": true, "говорит": true, "слово": true,
	"слова": true, "фраза": true, "фразу": true, "речь": true, "речи": true,
}

// speechSearchPhrase собирает из запроса оператора то, что может прозвучать
// в речи.
//
// Берутся все значимые слова запроса, а не только те, что разбор не опознал
// как класс или цвет: «красная машина» — это и класс с цветом, и слова,
// которые человек мог сказать вслух, и искать их во фразах так же полезно.
// Отбрасываются служебные слова вопроса и слова короче трёх букв: «в», «на»,
// «и» встречаются во фразе где угодно и принесли бы весь журнал.
func speechSearchPhrase(search archiveSearch) string {
	words := make([]string, 0, 4)
	seen := make(map[string]bool, 4)

	for _, raw := range strings.Fields(search.Query) {
		word := strings.ToLower(strings.TrimFunc(raw, func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r)
		}))
		if len([]rune(word)) < 3 || speechStopWords[word] || seen[word] {
			continue
		}
		seen[word] = true
		words = append(words, word)
	}
	return strings.Join(words, " ")
}

// speechCandidates ищет фразы, в которых прозвучали слова запроса.
//
// Полнотекстовый поиск с русской морфологией: Whisper записал «кролика»,
// оператор написал «кролик» — слово одно и то же. Результат — событие речи:
// в Caption лежит сама фраза, в MatchedName — узнанный голос, а звук
// отдаётся по id события (см. /audio/events/{id}/clip).
func (h *ArchiveSearchHandler) speechCandidates(
	ctx context.Context, from, to time.Time, cameras []uuid.UUID,
	search archiveSearch, limit int,
) ([]SemanticResult, error) {
	phrase := speechSearchPhrase(search)
	if phrase == "" {
		return nil, nil
	}

	args := []any{from.UTC(), to.UTC()}
	nextArg := 3

	cameraCondition := ""
	if cameras != nil {
		cameraCondition = ` AND a.camera_id = ANY($` + strconv.Itoa(nextArg) + `::uuid[])`
		args = append(args, cameras)
		nextArg++
	}

	args = append(args, phrase)
	phraseArg := nextArg

	query := `
		SELECT a.id, a.camera_id, COALESCE(c.name, ''), a.timestamp,
		       COALESCE(a.transcript, ''),
		       COALESCE(a.metadata->'speaker'->>'name', '')
		FROM audio_events a
		LEFT JOIN cameras c ON c.id = a.camera_id
		WHERE a.timestamp >= $1 AND a.timestamp < $2
		  AND a.event_class = 'speech'` + cameraCondition +
		` AND COALESCE(a.transcript, '') <> ''
		  AND ` + speechMatchCondition("a.", phraseArg) + `
		ORDER BY a.timestamp DESC LIMIT ` + strconv.Itoa(limit)

	rows, err := h.db.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	hits := make([]SemanticResult, 0, limit)
	for rows.Next() {
		var (
			hit       SemanticResult
			timestamp time.Time
		)
		if scanErr := rows.Scan(&hit.EventID, &hit.CameraID, &hit.CameraName,
			&timestamp, &hit.Caption, &hit.MatchedName); scanErr != nil {
			continue
		}
		hit.Timestamp = timestamp.In(localZone()).Format(time.RFC3339)
		hit.ObjectClass = "speech"
		// Совпадение по словам, а не по картинке: кадра у речи нет.
		hit.Lexical = true
		hits = append(hits, hit)
	}
	return hits, rows.Err()
}
