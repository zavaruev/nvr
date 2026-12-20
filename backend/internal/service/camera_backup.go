package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/nvr/backend/internal/domain"
	"github.com/nvr/backend/internal/repository/postgres"
	"github.com/rs/zerolog/log"
)

// Каталог резервных копий настроек камер.
//
// На диске, а не в базе: копия — это снимок файлов камеры, и держать её
// рядом с образами прошивок удобнее — её видно, можно забрать руками и не
// нужна миграция для хранения текста.
const cameraBackupDir = "/var/lib/nvr/camera-backups"

// backupFile — файл камеры, который попадает в копию настроек.
//
// Список намеренно короткий: настройки Majestic — это всё, что оператор
// меняет в карточке (потоки, SIP, ночной режим, ONVIF). Ключи и пароли
// доступа (dropbear, WireGuard) в копию не кладём — они не «настройки», а
// секреты, и файл с ними на сервере был бы лишней копией ключей.
var backupFiles = []string{"/etc/majestic.yaml", "/etc/os-release"}

// CameraBackup — резервная копия настроек камеры (описание, без содержимого).
type CameraBackup struct {
	// Name — имя файла копии: дата и имя камеры, например
	// 20261215-113022_на_гараже. По нему копию узнают без открытия.
	Name       string    `json:"name"`
	CreatedAt  time.Time `json:"created_at"`
	CameraName string    `json:"camera_name,omitempty"`
	// Build — сборка, с которой снята копия: видно, к какой версии
	// относятся настройки.
	Build    string   `json:"build,omitempty"`
	Option   string   `json:"option,omitempty"`
	Platform string   `json:"platform,omitempty"`
	Size     int      `json:"size"`
	Files    []string `json:"files,omitempty"`
}

// cameraBackupContent — то, что лежит в файле копии.
type cameraBackupContent struct {
	CameraID   string    `json:"camera_id"`
	CameraName string    `json:"camera_name"`
	CreatedAt  time.Time `json:"created_at"`
	Build      string    `json:"build,omitempty"`
	Option     string    `json:"option,omitempty"`
	Platform   string    `json:"platform,omitempty"`
	Version    string    `json:"version,omitempty"`
	// Files — путь на камере → содержимое файла (текстом).
	Files map[string]string `json:"files"`
}

// CameraBackupService — резервные копии настроек камер OpenIPC.
//
// Копия снимается по SSH прямо с камеры и восстанавливается обратно тем же
// путём. Это нужно перед обновлением прошивки: она переписывает раздел
// целиком, и настройки могут сброситься — проверено на камере «на гараже»
// после обновления на сборку с четырьмя блоками overlay.
type CameraBackupService struct {
	repo *postgres.CameraRepo
	ssh  *CameraSSH
}

func NewCameraBackupService(repo *postgres.CameraRepo) *CameraBackupService {
	if err := os.MkdirAll(cameraBackupDir, 0o755); err != nil {
		log.Warn().Err(err).Str("каталог", cameraBackupDir).
			Msg("не удалось создать каталог резервных копий камер")
	}
	return &CameraBackupService{repo: repo, ssh: NewCameraSSH()}
}

// backupNameRe — имя копии: только безопасные символы. Имя камеры человек
// может назвать как угодно («на гараже / 2»), поэтому из него для файла
// оставляем буквы, цифры, дефис и подчёркивание.
var backupNameRe = regexp.MustCompile(`^[\p{L}\p{N}_-]+$`)

// sshTarget достаёт камеру и учётные данные для SSH (как у прошивок).
func (s *CameraBackupService) sshTarget(ctx context.Context, id uuid.UUID) (*domain.Camera, string, string, error) {
	cam, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return nil, "", "", err
	}
	if cam.IP == "" {
		return cam, "", "", fmt.Errorf("у камеры не задан IP-адрес")
	}
	username, password := credentialsFromSettings(cam.Settings)
	if username == "" {
		username = "root"
	}
	if password == "" {
		return cam, "", "", fmt.Errorf("у камеры не задан пароль для SSH")
	}
	return cam, username, password, nil
}

// Create снимает резервную копию настроек камеры.
func (s *CameraBackupService) Create(ctx context.Context, id uuid.UUID) (*CameraBackup, error) {
	cam, username, password, err := s.sshTarget(ctx, id)
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(string(cam.Vendor), "openipc") {
		return nil, fmt.Errorf("резервные копии поддерживаются только для камер OpenIPC")
	}

	// Читаем все файлы одним заходом по SSH: каждый вызов — новое
	// соединение с камерой, а она на это тратит заметное время.
	var cmd strings.Builder
	for i, f := range backupFiles {
		if i > 0 {
			cmd.WriteString("; echo '@@FILE@@'; ")
		}
		cmd.WriteString("cat " + f + " 2>/dev/null")
	}
	out, err := s.ssh.WithPassword(password).Run(ctx, cam.IP, username, cmd.String())
	if err != nil {
		return nil, fmt.Errorf("камера не ответила по SSH: %v", err)
	}

	parts := strings.Split(out, "@@FILE@@")
	files := map[string]string{}
	for i, f := range backupFiles {
		if i < len(parts) {
			text := strings.TrimLeft(parts[i], "\n")
			// Файл, которого на камере нет (старая сборка), в копию не
			// попадает: пустой файл при восстановлении затёр бы рабочий.
			if strings.TrimSpace(text) != "" {
				files[f] = text
			}
		}
	}
	if files["/etc/majestic.yaml"] == "" {
		return nil, fmt.Errorf("на камере не найден /etc/majestic.yaml — копировать нечего")
	}

	now := time.Now()
	osInfo := parseOSRelease(files["/etc/os-release"])
	content := cameraBackupContent{
		CameraID:   id.String(),
		CameraName: cam.Name,
		CreatedAt:  now,
		Build:      osInfo["BUILD_ID"],
		Option:     osInfo["BUILD_OPTION"],
		Platform:   osInfo["BUILD_PLATFORM"],
		Version:    osInfo["OPENIPC_VERSION"],
		Files:      files,
	}

	dir := filepath.Join(cameraBackupDir, id.String())
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("не удалось создать каталог копий: %w", err)
	}
	name := now.Format("20060102-150405") + "_" + safeFilePart(cam.Name)
	data, err := json.MarshalIndent(content, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, name+".json"), data, 0o644); err != nil {
		return nil, fmt.Errorf("не удалось сохранить копию: %w", err)
	}

	// Ответ собираем из того, что записали: клиенту нужен список, а не
	// повторное чтение каталога.
	fileList := make([]string, 0, len(files))
	for f := range files {
		fileList = append(fileList, f)
	}
	sort.Strings(fileList)
	log.Info().Str("камера", cam.Name).Str("копия", name).Msg("резервная копия настроек снята")
	return &CameraBackup{
		Name:       name,
		CreatedAt:  now,
		CameraName: cam.Name,
		Build:      content.Build,
		Option:     content.Option,
		Platform:   content.Platform,
		Size:       len(data),
		Files:      fileList,
	}, nil
}

// safeFilePart превращает имя камеры в часть имени файла.
func safeFilePart(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r >= 'а' && r <= 'я':
			b.WriteRune(r)
		case r == ' ' || r == '-' || r == '_':
			b.WriteRune('_')
		}
	}
	out := strings.Trim(b.String(), "_")
	if out == "" {
		return "camera"
	}
	if len([]rune(out)) > 40 {
		out = string([]rune(out)[:40])
	}
	return out
}

// List возвращает резервные копии камеры, от новых к старым.
func (s *CameraBackupService) List(ctx context.Context, id uuid.UUID) ([]CameraBackup, error) {
	dir := filepath.Join(cameraBackupDir, id.String())
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []CameraBackup{}, nil
		}
		return nil, err
	}
	out := make([]CameraBackup, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		name := strings.TrimSuffix(e.Name(), ".json")
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		var c cameraBackupContent
		if err := json.Unmarshal(raw, &c); err != nil {
			continue
		}
		fileList := make([]string, 0, len(c.Files))
		for f := range c.Files {
			fileList = append(fileList, f)
		}
		sort.Strings(fileList)
		out = append(out, CameraBackup{
			Name:       name,
			CreatedAt:  c.CreatedAt,
			CameraName: c.CameraName,
			Build:      c.Build,
			Option:     c.Option,
			Platform:   c.Platform,
			Size:       len(raw),
			Files:      fileList,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, nil
}

// HasAny — есть ли у камеры хоть одна резервная копия.
//
// Нужно перед обновлением прошивки: обновление переписывает раздел и может
// сбросить настройки, и запускать его без копии значило бы потерять их.
func (s *CameraBackupService) HasAny(ctx context.Context, id uuid.UUID) (bool, error) {
	list, err := s.List(ctx, id)
	if err != nil {
		return false, err
	}
	return len(list) > 0, nil
}

// load читает файл резервной копии и проверяет, что она принадлежит камере.
func (s *CameraBackupService) load(id uuid.UUID, name string) (*cameraBackupContent, string, error) {
	if !backupNameRe.MatchString(name) {
		return nil, "", fmt.Errorf("недопустимое имя резервной копии")
	}
	path := filepath.Join(cameraBackupDir, id.String(), name+".json")
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, "", fmt.Errorf("резервная копия не найдена")
		}
		return nil, "", err
	}
	var c cameraBackupContent
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, "", fmt.Errorf("файл копии повреждён: %w", err)
	}
	return &c, name, nil
}

// Restore записывает настройки из резервной копии обратно на камеру.
//
// Восстанавливается только majestic.yaml: os-release принадлежит прошивке,
// и переписывать его из копии значило бы соврать о версии установленной
// сборки. После записи Majestic перезапускается, иначе новые настройки не
// применятся.
func (s *CameraBackupService) Restore(ctx context.Context, id uuid.UUID, name string) error {
	c, _, err := s.load(id, name)
	if err != nil {
		return err
	}
	text := c.Files["/etc/majestic.yaml"]
	if strings.TrimSpace(text) == "" {
		return fmt.Errorf("в копии нет настроек Majestic")
	}
	cam, username, password, err := s.sshTarget(ctx, id)
	if err != nil {
		return err
	}

	// Содержимое передаём в base64: в конфигурации есть кавычки, переводы
	// строк и символы, которые шелл иначе съел бы.
	encoded := base64.StdEncoding.EncodeToString([]byte(text))
	command := fmt.Sprintf(
		`echo '%s' | base64 -d > /etc/majestic.yaml && sync && (/etc/init.d/S95majestic restart >/dev/null 2>&1 &) ; echo restored`,
		encoded)
	out, err := s.ssh.WithPassword(password).Run(ctx, cam.IP, username, command)
	if err != nil {
		return fmt.Errorf("не удалось восстановить настройки: %v", err)
	}
	if !strings.Contains(out, "restored") {
		return fmt.Errorf("камера не приняла настройки: %s", strings.TrimSpace(out))
	}
	log.Info().Str("камера", cam.Name).Str("копия", name).Msg("настройки камеры восстановлены из копии")
	return nil
}

// Delete удаляет резервную копию.
func (s *CameraBackupService) Delete(id uuid.UUID, name string) error {
	if !backupNameRe.MatchString(name) {
		return fmt.Errorf("недопустимое имя резервной копии")
	}
	err := os.Remove(filepath.Join(cameraBackupDir, id.String(), name+".json"))
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("резервная копия не найдена")
	}
	return err
}
