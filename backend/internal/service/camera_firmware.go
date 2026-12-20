package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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

// Каталог образов камер — отдельно от образов СКУД: те раздаёт контроллерам
// через ACS, и смешение наборов показало бы в списке камер прошивки
// домофонных панелей.
const cameraFirmwareDir = "/var/lib/nvr/firmware/cameras"

// CameraFirmwareImage — образ прошивки OpenIPC, загруженный на сервер.
type CameraFirmwareImage struct {
	Name string `json:"name"`
	// Platform — платформа сборки из имени образа (ssc338q_ultimate): по ней
	// определяется, какой камере образ подходит.
	Platform string    `json:"platform,omitempty"`
	Option   string    `json:"option,omitempty"` // lite / ultimate
	SoC      string    `json:"soc,omitempty"`    // ssc338q
	Size     int64     `json:"size"`
	SHA256   string    `json:"sha256,omitempty"`
	Uploaded time.Time `json:"uploaded_at"`
}

// CameraFirmwareBuild — сборка, доступная для установки на камеру.
type CameraFirmwareBuild struct {
	// Build — идентификатор сборки (nightly-20261212-db697d4) или имя нашего
	// образа, если сборка лежит на сервере.
	Build string `json:"build"`
	// Source — откуда брать: openipc (штатный сервер) или server (наш образ).
	Source    string `json:"source"`
	Image     string `json:"image,omitempty"`
	Installed bool   `json:"installed"`
	Newer     bool   `json:"newer"`
}

// CameraFirmwareStatus — что стоит на камере и что для неё доступно.
type CameraFirmwareStatus struct {
	// Supported — умеет ли прошиваться штатным апдейтером OpenIPC. У камер
	// других производителей такого пути нет, и кнопка «Обновить» была бы
	// обманом.
	Supported bool                  `json:"supported"`
	Installed string                `json:"installed,omitempty"` // BUILD_ID
	Version   string                `json:"version,omitempty"`   // OPENIPC_VERSION
	Option    string                `json:"option,omitempty"`    // lite / ultimate
	Platform  string                `json:"platform,omitempty"`
	SoC       string                `json:"soc,omitempty"`
	Builds    []CameraFirmwareBuild `json:"builds,omitempty"`
	HasUpdate bool                  `json:"has_update"`
	// OverlayOK — сохраняются ли настройки камеры между перезагрузками.
	// nil — определить не удалось. false означает, что /overlay смонтирован
	// как tmpfs: настройки (пароль, SIP, потоки) живут только в памяти и
	// пропадут при первой перезагрузке. Так бывает, когда сборка занимает
	// столько места, что под rootfs_data остаётся меньше пяти блоков, и
	// jffs2 отказывается монтироваться («Too few erase blocks»).
	OverlayOK *bool `json:"overlay_ok,omitempty"`
	// Error — почему не удалось спросить камеру: нет SSH, нет доступа,
	// не OpenIPC. Оператору нужен текст причины, а не пустой список.
	Error string `json:"error,omitempty"`
}

// CameraFirmwareUpdate — что именно поставить на камеру.
type CameraFirmwareUpdate struct {
	// Build — сборка с сервера OpenIPC (передаётся в sysupgrade --build).
	Build string `json:"build,omitempty"`
	// Image — имя образа на нашем сервере (передаётся в sysupgrade --url).
	Image string `json:"image,omitempty"`
	// URL — адрес образа, доступный камере. Заполняет обработчик: адрес
	// зависит от того, по какому адресу к серверу обратился интерфейс.
	URL string `json:"-"`
}

// CameraFirmwareService — обновление прошивок камер OpenIPC.
//
// Всё, что здесь есть, — обёртки над штатным апдейтером камеры OpenIPC.
//
// Работает через штатный апдейтер самой камеры (sysupgrade): он сам знает
// разметку флеша и проверяет целостность образа. Своя заливка через
// mtd/ubiformat повторила бы его логику и однажды испортила бы камеру,
// поэтому здесь только команды и разбор их ответа.
type CameraFirmwareService struct {
	repo *postgres.CameraRepo
	ssh  *CameraSSH
}

func NewCameraFirmwareService(repo *postgres.CameraRepo) *CameraFirmwareService {
	if err := os.MkdirAll(cameraFirmwareDir, 0o755); err != nil {
		log.Warn().Err(err).Str("каталог", cameraFirmwareDir).
			Msg("не удалось создать каталог образов камер")
	}
	return &CameraFirmwareService{repo: repo, ssh: NewCameraSSH()}
}

// buildIDRe — вид идентификатора сборки OpenIPC (nightly-20261212-db697d4).
//
// Проверяется перед подстановкой в команду камеры: значение приходит из
// запроса, а подставляется в шелл, и без проверки сюда можно было бы
// прислать что угодно.
var buildIDRe = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// imageNameRe — допустимое имя файла образа.
var imageNameRe = regexp.MustCompile(`^[A-Za-z0-9._+-]+\.(tgz|tar\.gz|bin)$`)

// legacyPlatformRe — платформа из старого BUILD_ID вида ssc338q-nor-lite-…
// (в сборках до появления поля BUILD_PLATFORM).
var legacyPlatformRe = regexp.MustCompile(`([a-z0-9]+)-nor-([a-z]+)`)

// imageURLRe — адрес образа на нашем сервере: его строит обработчик и
// подставляет в команду камеры.
var imageURLRe = regexp.MustCompile(`^https?://[A-Za-z0-9._:/\-]+$`)

// cameraPlatform — какую платформу считаем устройством OpenIPC.
func isOpenIPCCamera(cam *domain.Camera) bool {
	return strings.EqualFold(string(cam.Vendor), "openipc")
}

// sshTarget достаёт камеру и её учётные данные для SSH.
func (s *CameraFirmwareService) sshTarget(ctx context.Context, id uuid.UUID) (*domain.Camera, string, string, error) {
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

// Status спрашивает камеру: что стоит и что можно поставить.
//
// Один заход по SSH на два вопроса (состав сборки и список обновлений):
// каждый вызов — это новое соединение с камерой, а она на каждое тратит
// заметное время.
func (s *CameraFirmwareService) Status(ctx context.Context, id uuid.UUID) (*CameraFirmwareStatus, error) {
	cam, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	st := &CameraFirmwareStatus{}
	if !isOpenIPCCamera(cam) {
		st.Error = "обновление прошивки поддерживается только для камер OpenIPC"
		return st, nil
	}
	cam, username, password, err := s.sshTarget(ctx, id)
	if err != nil {
		st.Error = err.Error()
		return st, nil
	}
	st.Supported = true

	// В одном вызове: состав установленной сборки и список доступных.
	// Разделитель нужен, чтобы отличить пустой список от ошибки.
	out, err := s.ssh.WithPassword(password).Run(ctx, cam.IP, username,
		`cat /etc/os-release; echo @@BUILDS@@; sysupgrade --list-builds 2>&1; echo @@OVERLAY@@; mount | grep " on /overlay "`)
	if err != nil {
		st.Error = "камера не ответила по SSH: " + err.Error()
		return st, nil
	}

	osPart, buildsPart := out, ""
	if i := strings.Index(out, "@@BUILDS@@"); i >= 0 {
		osPart, buildsPart = out[:i], out[i+len("@@BUILDS@@"):]
	}
	// Отдельно — чем смонтирован overlay: от этого зависит, переживут ли
	// настройки перезагрузку.
	if i := strings.Index(buildsPart, "@@OVERLAY@@"); i >= 0 {
		mountLine := buildsPart[i+len("@@OVERLAY@@"):]
		buildsPart = buildsPart[:i]
		switch {
		case strings.Contains(mountLine, "jffs2"):
			ok := true
			st.OverlayOK = &ok
		case strings.Contains(mountLine, "tmpfs"):
			ok := false
			st.OverlayOK = &ok
		}
	}
	info := parseOSRelease(osPart)
	st.Version = info["OPENIPC_VERSION"]
	st.Installed = info["BUILD_ID"]
	st.Option = info["BUILD_OPTION"]
	st.Platform = info["BUILD_PLATFORM"]
	if st.Platform == "" {
		// Старые сборки поля BUILD_PLATFORM не имеют: собираем из того, что
		// есть, иначе образ нашего сервера не с чем сравнить.
		if sm := legacyPlatformRe.FindStringSubmatch(strings.ToLower(strings.TrimSpace(info["BUILD_ID"]))); sm != nil {
			st.SoC, st.Option = sm[1], sm[2]
			st.Platform = st.SoC + "_" + st.Option
		}
	}
	if st.SoC == "" {
		st.SoC = strings.TrimSuffix(st.Platform, "_"+st.Option)
	}

	// Штатные сборки OpenIPC: строки с отступом, установленная помечена «*».
	installedSeen := false
	for _, raw := range strings.Split(buildsPart, "\n") {
		line := strings.TrimSpace(raw)
		if !strings.HasPrefix(line, "nightly-") && !strings.HasPrefix(line, "*") {
			continue
		}
		installed := strings.HasPrefix(line, "*")
		buildID := strings.TrimSpace(strings.TrimPrefix(line, "*"))
		if !buildIDRe.MatchString(buildID) {
			continue
		}
		if installed {
			installedSeen = true
		}
		st.Builds = append(st.Builds, CameraFirmwareBuild{
			Build:     buildID,
			Source:    "openipc",
			Installed: installed,
		})
	}
	if !installedSeen && st.Installed != "" {
		// Список пришёл без звёздочки: помечаем установленную сами, иначе
		// непонятно, относительно чего считать «новее».
		for i := range st.Builds {
			if st.Builds[i].Build == st.Installed {
				st.Builds[i].Installed = true
				installedSeen = true
			}
		}
	}
	// «Новее» — всё, что стоит в списке выше установленной: sysupgrade
	// отдаёт сборки от новых к старым.
	if installedSeen {
		seenInstalled := false
		for i := range st.Builds {
			if st.Builds[i].Installed {
				seenInstalled = true
				continue
			}
			st.Builds[i].Newer = !seenInstalled
		}
	}

	// Наши образы: подходят те, у кого платформа совпадает с камерой.
	images, err := s.ListImages()
	if err == nil {
		for _, img := range images {
			if img.Platform == "" || img.Platform != st.Platform {
				continue
			}
			st.Builds = append(st.Builds, CameraFirmwareBuild{
				Build:  img.Name,
				Source: "server",
				Image:  img.Name,
			})
		}
	}

	for _, b := range st.Builds {
		if b.Newer {
			st.HasUpdate = true
		}
	}
	return st, nil
}

// platformOf читает платформу установленной сборки камеры.
//
// Отдельно от Status: при запуске обновления нужен только профиль, а
// тянуть заодно список сборок значило бы лишний раз просить камеру в
// интернет.
func (s *CameraFirmwareService) platformOf(ctx context.Context, cam *domain.Camera, username, password string) string {
	out, err := s.ssh.WithPassword(password).Run(ctx, cam.IP, username, `grep -E '^(BUILD_PLATFORM|BUILD_ID)=' /etc/os-release`)
	if err != nil {
		return ""
	}
	info := parseOSRelease(out)
	if p := info["BUILD_PLATFORM"]; p != "" {
		return p
	}
	if sm := legacyPlatformRe.FindStringSubmatch(strings.ToLower(info["BUILD_ID"])); sm != nil {
		return sm[1] + "_" + sm[2]
	}
	return ""
}

// parseOSRelease разбирает /etc/os-release в карту (значения без кавычек).
func parseOSRelease(text string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		out[strings.TrimSpace(k)] = strings.Trim(strings.TrimSpace(v), `"'`)
	}
	return out
}

// StartUpdate запускает обновление прошивки камеры.
//
// Запуск асинхронный: прошивка занимает минуты и перезагружает камеру, и
// держать HTTP-запрос всё это время нельзя. Успех здесь означает «команда
// принята камерой», а не «прошивка установлена» — итог оператор увидит в
// том же Status, когда камера вернётся.
func (s *CameraFirmwareService) StartUpdate(ctx context.Context, id uuid.UUID, in CameraFirmwareUpdate) error {
	cam, username, password, err := s.sshTarget(ctx, id)
	if err != nil {
		return err
	}
	if !isOpenIPCCamera(cam) {
		return fmt.Errorf("обновление прошивки поддерживается только для камер OpenIPC")
	}

	var args string
	switch {
	case in.Image != "":
		if !imageNameRe.MatchString(in.Image) {
			return fmt.Errorf("недопустимое имя образа")
		}
		if in.URL == "" {
			return fmt.Errorf("не задан адрес сервера для скачивания образа")
		}
		// Адрес подставляется в шелл: допускаем только то, что построил
		// обработчик, — схему http/https и безопасные символы.
		if !imageURLRe.MatchString(in.URL) {
			return fmt.Errorf("недопустимый адрес образа")
		}
		// Платформа образа может отличаться от установленной (lite ↔
		// ultimate): это другая сборка для той же железки, и штатная
		// проверка профиля её бы отвергла. Разрешаем сознательно, потому
		// что оператор выбрал образ вручную.
		// --force_ver: образ с нашего сервера ставим даже той же или более
		// старой сборки — так делают откат и перепрошивку после сброса.
		// --force_soc: платформа могла смениться (lite ↔ ultimate) — это
		// другая сборка для той же железки, и штатная проверка профиля её
		// бы отвергла, а оператор выбрал образ вручную.
		force := " --force_ver"
		img, imgErr := s.findImage(in.Image)
		curPlatform := s.platformOf(ctx, cam, username, password)
		if imgErr == nil && img.Platform != "" && curPlatform != "" && img.Platform != curPlatform {
			force += " --force_soc"
		}
		args = fmt.Sprintf("--url=%s%s", in.URL, force)
	case in.Build != "":
		if !buildIDRe.MatchString(in.Build) {
			return fmt.Errorf("недопустимый идентификатор сборки")
		}
		args = "--build=" + in.Build
	default:
		return fmt.Errorf("не указано, что устанавливать")
	}

	// nohup и перенаправление вывода: SSH-сессия закрывается сразу, а
	// sysupgrade должен продолжить работу и после этого. Лог остаётся в
	// /tmp (tmpfs): перезагрузка его сотрёт, но до неё он читаем.
	command := fmt.Sprintf(
		`nohup sh -c 'sysupgrade %s > /tmp/nvr-upgrade.log 2>&1' </dev/null >/dev/null 2>&1 & echo started`,
		args)
	out, err := s.ssh.WithPassword(password).Run(ctx, cam.IP, username, command)
	if err != nil {
		return fmt.Errorf("не удалось запустить обновление: %v", err)
	}
	if !strings.Contains(out, "started") {
		return fmt.Errorf("камера не приняла команду обновления: %s", strings.TrimSpace(out))
	}
	log.Info().Str("камера", cam.IP).Str("аргументы", args).
		Msg("запущено обновление прошивки камеры")
	return nil
}

// ListImages возвращает образы камер, лежащие на сервере.
//
// Источник истины — каталог, а не база: образ это файл, и при ручном
// добавлении файла список не должен расходиться с содержимым.
func (s *CameraFirmwareService) ListImages() ([]CameraFirmwareImage, error) {
	entries, err := os.ReadDir(cameraFirmwareDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []CameraFirmwareImage{}, nil
		}
		return nil, err
	}
	out := make([]CameraFirmwareImage, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || !imageNameRe.MatchString(e.Name()) {
			continue
		}
		full := filepath.Join(cameraFirmwareDir, e.Name())
		info, err := e.Info()
		if err != nil {
			continue
		}
		img := CameraFirmwareImage{
			Name:     e.Name(),
			Size:     info.Size(),
			Uploaded: info.ModTime(),
		}
		img.SoC, img.Option, img.Platform = platformFromName(e.Name())
		// Хэш считаем при листинге: файлов единицы, а отдельное поле в базе
		// разошлось бы с файлом при ручном копировании.
		if sum, err := fileSHA256(full); err == nil {
			img.SHA256 = sum
		}
		out = append(out, img)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Uploaded.After(out[j].Uploaded) })
	return out, nil
}

// platformFromName разбирает платформу из имени образа OpenIPC
// (openipc.ssc338q-nor-ultimate-split.tgz → ssc338q / ultimate).
//
// Имя — единственный источник этих сведений: содержимое образа для
// определения платформы пришлось бы распаковывать, а имя OpenIPC и так
// содержит всё нужное.
func platformFromName(name string) (soc, option, platform string) {
	base := strings.ToLower(name)
	base = strings.TrimSuffix(base, ".tgz")
	base = strings.TrimSuffix(base, ".tar.gz")
	base = strings.TrimPrefix(base, "openipc.")
	base = strings.TrimSuffix(base, "-split")
	parts := strings.Split(base, "-")
	if len(parts) < 3 {
		return "", "", ""
	}
	soc, option = parts[0], parts[2]
	if soc == "" || option == "" {
		return "", "", ""
	}
	return soc, option, soc + "_" + option
}

func (s *CameraFirmwareService) findImage(name string) (*CameraFirmwareImage, error) {
	images, err := s.ListImages()
	if err != nil {
		return nil, err
	}
	for i := range images {
		if images[i].Name == name {
			return &images[i], nil
		}
	}
	return nil, fmt.Errorf("образ не найден")
}

// SaveImage сохраняет загруженный образ на сервер.
func (s *CameraFirmwareService) SaveImage(name string, data []byte) (*CameraFirmwareImage, error) {
	// Имя файла задаёт и платформу, и путь на диске: без проверки сюда
	// можно было бы прислать ../ и записать файл куда угодно.
	if !imageNameRe.MatchString(name) {
		return nil, fmt.Errorf("имя файла должно быть вида openipc.ssc338q-nor-ultimate-split.tgz")
	}
	full := filepath.Join(cameraFirmwareDir, name)
	if _, err := os.Stat(full); err == nil {
		return nil, fmt.Errorf("образ с таким именем уже загружен")
	}
	if err := os.WriteFile(full, data, 0o644); err != nil {
		return nil, fmt.Errorf("не удалось сохранить образ: %w", err)
	}
	sum := sha256.Sum256(data)
	img := &CameraFirmwareImage{
		Name:     name,
		Size:     int64(len(data)),
		SHA256:   hex.EncodeToString(sum[:]),
		Uploaded: time.Now(),
	}
	img.SoC, img.Option, img.Platform = platformFromName(name)
	return img, nil
}

// DeleteImage удаляет образ с сервера.
func (s *CameraFirmwareService) DeleteImage(name string) error {
	if !imageNameRe.MatchString(name) {
		return fmt.Errorf("недопустимое имя файла")
	}
	err := os.Remove(filepath.Join(cameraFirmwareDir, name))
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("образ не найден")
	}
	return err
}

// OpenImage открывает образ для раздачи камере.
func (s *CameraFirmwareService) OpenImage(name string) (*os.File, *CameraFirmwareImage, error) {
	if !imageNameRe.MatchString(name) {
		return nil, nil, fmt.Errorf("недопустимое имя файла")
	}
	full := filepath.Join(cameraFirmwareDir, name)
	f, err := os.Open(full)
	if err != nil {
		return nil, nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	img := &CameraFirmwareImage{
		Name:     name,
		Size:     st.Size(),
		Uploaded: st.ModTime(),
	}
	img.SoC, img.Option, img.Platform = platformFromName(name)
	return f, img, nil
}
