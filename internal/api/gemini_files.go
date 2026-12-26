package api

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

const geminiFilesURIPrefix = "https://generativelanguage.googleapis.com/v1beta/files/"

// geminiUploadTTL 为可续传上传会话在两次请求之间的保留时长
const geminiUploadTTL = time.Hour

// geminiFileRetention 为 Files API 上传文件自上传起的保留时长
const geminiFileRetention = 48 * time.Hour

// geminiFileNames 把 Drive 文件 ID 编码为 Files API 资源 ID 允许的小写字母与数字
var geminiFileNames = base32.StdEncoding.WithPadding(base32.NoPadding)

// geminiFileMetadata 是创建文件请求携带的文件元数据
type geminiFileMetadata struct {
	File struct {
		Name        string `json:"name"`
		DisplayName string `json:"displayName"`
		MIMEType    string `json:"mimeType"`
	} `json:"file"`
}

// geminiFileAliasPattern 是客户端可指定的文件 ID：小写字母、数字与连字符，不以连字符开头或结尾，最长 40 个字符
var geminiFileAliasPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,38}[a-z0-9])?$`)

// geminiFileIDs 列出全部上传文件并返回公开文件 ID 对应的 Drive 文件 ID
func geminiFileIDs(ctx context.Context, service aistudio.FileService) (map[string]string, error) {
	files, err := service.ListFiles(ctx)
	if err != nil {
		return nil, err
	}
	ids := make(map[string]string, len(files))
	for _, file := range files {
		ids[geminiPublicFileID(file)] = file.ID
	}
	return ids, nil
}

// geminiFileDriveID 解析 files/ 资源名：本服务签发的 ID 直接解码，客户端指定的 ID 从文件列表查找
func geminiFileDriveID(ctx context.Context, service aistudio.FileService, name string) (string, bool, error) {
	if driveID, ok := geminiDriveID(name); ok {
		return driveID, true, nil
	}
	ids, err := geminiFileIDs(ctx, service)
	if err != nil {
		return "", false, err
	}
	driveID, ok := ids[strings.TrimPrefix(name, "files/")]
	return driveID, ok, nil
}

// resolveGeminiFileNames 将内容中 Files API URI 形式的公开文件 ID 解析替换为对应的 Drive 文件 ID
func resolveGeminiFileNames(ctx context.Context, service aistudio.Service, contents []aistudio.Content) error {
	files, ok := service.(aistudio.FileService)
	if !ok {
		return nil
	}
	var ids map[string]string
	for contentIndex := range contents {
		for partIndex := range contents[contentIndex].Parts {
			file := contents[contentIndex].Parts[partIndex].File
			if file == nil || !geminiFilesAPIURI(file.ID) {
				continue
			}
			if ids == nil {
				var err error
				if ids, err = geminiFileIDs(ctx, files); err != nil {
					return err
				}
			}
			_, name, _ := strings.Cut(file.ID, "/files/")
			if driveID, found := ids[name]; found {
				file.ID = driveID
			}
		}
	}
	return nil
}

// geminiUploadSession 保存单次可续传上传的元数据、选号上下文与临时分块文件
// alias、name、mime、share、scope 与 apiKey 创建后只读，其余状态字段均由 mu 保护
// 与 geminiUploads.mu 同时获取时须先锁 session.mu 再锁 uploads.mu
type geminiUploadSession struct {
	mu       sync.Mutex
	alias    string
	name     string
	mime     string
	share    *bool
	scope    context.Context
	apiKey   string
	received int64
	buffer   *os.File
	expires  time.Time
	timer    *time.Timer
	done     bool
}

// geminiUploads 管理进行中的可续传上传会话，sessions 由 mu 保护
type geminiUploads struct {
	mu       sync.Mutex
	sessions map[string]*geminiUploadSession
}

func newGeminiUploads() *geminiUploads {
	return &geminiUploads{sessions: make(map[string]*geminiUploadSession)}
}

// start 登记新的上传会话并返回会话 ID，会话闲置超过保留时长后删除
func (uploads *geminiUploads) start(session *geminiUploadSession) string {
	id := rand.Text()
	session.expires = time.Now().Add(geminiUploadTTL)
	session.timer = time.AfterFunc(geminiUploadTTL, func() {
		session.mu.Lock()
		defer session.mu.Unlock()
		if !session.done && !time.Now().Before(session.expires) {
			uploads.discard(id, session)
		}
	})
	uploads.mu.Lock()
	uploads.sessions[id] = session
	uploads.mu.Unlock()
	return id
}

func (uploads *geminiUploads) get(id string) *geminiUploadSession {
	uploads.mu.Lock()
	defer uploads.mu.Unlock()
	return uploads.sessions[id]
}

// discard 从会话表移除并关闭删除临时分块文件，调用方须持有 session.mu
func (uploads *geminiUploads) discard(id string, session *geminiUploadSession) {
	uploads.mu.Lock()
	if uploads.sessions[id] == session {
		delete(uploads.sessions, id)
	}
	uploads.mu.Unlock()
	session.done = true
	session.timer.Stop()
	if session.buffer != nil {
		_ = session.buffer.Close()
		_ = os.Remove(session.buffer.Name())
		session.buffer = nil
	}
}

// geminiFileID 返回 Drive 文件对应的 Files API 资源 ID
func geminiFileID(driveID string) string {
	return strings.ToLower(geminiFileNames.EncodeToString([]byte(driveID)))
}

// geminiDriveID 解析本服务签发的 Files API 资源 ID 或 files/ 资源名，签发的 ID 长于客户端可指定的文件 ID
func geminiDriveID(name string) (string, bool) {
	name = strings.TrimPrefix(name, "files/")
	if geminiFileAliasPattern.MatchString(name) {
		return "", false
	}
	decoded, err := geminiFileNames.DecodeString(strings.ToUpper(name))
	if err != nil || len(decoded) == 0 {
		return "", false
	}
	for _, char := range decoded {
		if !(char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z' || char >= '0' && char <= '9' || char == '-' || char == '_') {
			return "", false
		}
	}
	return string(decoded), true
}

// geminiUploadedFileID 返回本服务签发的 Files API 文件 URI 对应的 Drive 文件 ID
func geminiUploadedFileID(uri string) (string, bool) {
	if !geminiFilesAPIURI(uri) {
		return "", false
	}
	parsed, _ := url.Parse(uri)
	_, name, _ := strings.Cut(parsed.Path, "/files/")
	return geminiDriveID(name)
}

func geminiPublicFileID(metadata aistudio.FileMetadata) string {
	return cmp.Or(metadata.Alias, geminiFileID(metadata.ID))
}

// geminiFileResource 是 Files API 的 File 资源，字段按 proto 字段号排列
type geminiFileResource struct {
	Name           string                   `json:"name"`
	DisplayName    string                   `json:"displayName"`
	MIMEType       string                   `json:"mimeType"`
	SizeBytes      string                   `json:"sizeBytes"`
	CreateTime     string                   `json:"createTime"`
	UpdateTime     string                   `json:"updateTime"`
	ExpirationTime string                   `json:"expirationTime,omitempty"`
	SHA256Hash     string                   `json:"sha256Hash,omitempty"`
	URI            string                   `json:"uri"`
	State          string                   `json:"state"`
	VideoMetadata  *geminiVideoFileMetadata `json:"videoMetadata,omitempty"`
	Source         string                   `json:"source"`
	// DriveLink 是分享后的 Google Drive 预览链接，标准没有这个字段
	DriveLink string `json:"driveLink,omitempty"`
}

type geminiVideoFileMetadata struct {
	VideoDuration string `json:"videoDuration"`
}

func geminiFileObject(metadata aistudio.FileMetadata) geminiFileResource {
	id := geminiPublicFileID(metadata)
	created := metadata.CreatedAt.UTC().Format(time.RFC3339Nano)
	file := geminiFileResource{
		Name: "files/" + id, DisplayName: metadata.Name, MIMEType: metadata.MIME,
		SizeBytes: strconv.FormatInt(metadata.Size, 10), CreateTime: created, UpdateTime: created,
		SHA256Hash: metadata.SHA256, URI: geminiFilesURIPrefix + id, State: "ACTIVE", Source: "UPLOADED",
	}
	if !metadata.ExpiresAt.IsZero() {
		file.ExpirationTime = metadata.ExpiresAt.UTC().Format(time.RFC3339Nano)
	}
	if metadata.VideoDuration > 0 {
		file.VideoMetadata = &geminiVideoFileMetadata{VideoDuration: strconv.FormatFloat(metadata.VideoDuration.Seconds(), 'f', -1, 64) + "s"}
	}
	if metadata.Shared {
		file.DriveLink = aistudio.DriveFileLink(metadata.ID)
	}
	return file
}

// handleGeminiFileUpload 按 X-Goog-Upload-Protocol 或 uploadType 开始可续传上传或完成 multipart 上传
func (s *server) handleGeminiFileUpload(w http.ResponseWriter, r *http.Request) {
	service, ok := s.service.(aistudio.FileService)
	if !ok {
		writeGeminiError(w, http.StatusBadRequest, "FAILED_PRECONDITION", "file upload is unavailable")
		return
	}
	protocol := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Goog-Upload-Protocol")))
	if protocol == "" {
		protocol = strings.ToLower(r.URL.Query().Get("uploadType"))
	}
	switch protocol {
	case "resumable":
		s.startGeminiUpload(w, r)
	case "multipart":
		s.uploadGeminiMultipart(w, r, service)
	default:
		writeGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "X-Goog-Upload-Protocol must be resumable or multipart")
	}
}

// startGeminiUpload 创建可续传上传会话，响应头 X-Goog-Upload-URL 为后续分块的上传地址
func (s *server) startGeminiUpload(w http.ResponseWriter, r *http.Request) {
	if command := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Goog-Upload-Command"))); command != "start" {
		writeGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "X-Goog-Upload-Command must be start")
		return
	}
	metadata, err := readGeminiFileMetadata(r.Body)
	if err != nil {
		writeGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", err.Error())
		return
	}
	alias, ok := checkGeminiFileAlias(w, metadata)
	if !ok {
		return
	}
	share, err := uploadShare(r.URL.Query().Get("share"))
	if err == nil {
		err = s.checkShare(share)
	}
	if err != nil {
		writeGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", publicReason(err))
		return
	}
	session := &geminiUploadSession{
		alias: alias, name: geminiUploadName(metadata, "", r), share: share,
		mime:   firstMediaType(r.Header.Get("X-Goog-Upload-Header-Content-Type"), metadata.File.MIMEType),
		scope:  aistudio.ContextWithSelectionScope(context.Background(), r.Context()),
		apiKey: accessLogAPIKey(r.Context()),
	}
	id := s.uploads.start(session)
	w.Header().Set("X-Goog-Upload-URL", requestOrigin(r)+"/upload/v1beta/files?upload_id="+url.QueryEscape(id)+"&upload_protocol=resumable")
	w.Header().Set("X-Goog-Upload-Status", "active")
	w.WriteHeader(http.StatusOK)
}

// geminiUploadHandler 让携带 upload_id 的分块请求凭上传会话鉴权，其余上传请求交给公开路由
func (s *server) geminiUploadHandler(public http.Handler) http.Handler {
	chunks := bodyLimitMiddleware(http.HandlerFunc(s.handleGeminiUploadChunk))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("upload_id") {
			chunks.ServeHTTP(w, r)
			return
		}
		public.ServeHTTP(w, r)
	})
}

// handleGeminiUploadChunk 处理可续传上传的 upload、finalize、query 与 cancel 命令，finalize 时上传全部内容
func (s *server) handleGeminiUploadChunk(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost && r.Method != http.MethodPut {
		w.Header().Set("Allow", "POST, PUT")
		writeGeminiError(w, http.StatusMethodNotAllowed, "INVALID_ARGUMENT", "upload commands require POST or PUT")
		return
	}
	id := r.URL.Query().Get("upload_id")
	session := s.uploads.get(id)
	if session == nil {
		writeGeminiUploadError(w, http.StatusNotFound, "NOT_FOUND", "upload session was not found", "final")
		return
	}
	markAccessLogAuthorized(r.Context(), session.apiKey)
	session.mu.Lock()
	defer session.mu.Unlock()
	if session.done {
		writeGeminiUploadError(w, http.StatusNotFound, "NOT_FOUND", "upload session was not found", "final")
		return
	}
	session.expires = time.Now().Add(geminiUploadTTL)
	session.timer.Reset(geminiUploadTTL)
	commands := make(map[string]bool)
	for _, command := range strings.Split(strings.ToLower(r.Header.Get("X-Goog-Upload-Command")), ",") {
		commands[strings.TrimSpace(command)] = true
	}
	switch {
	case commands["cancel"]:
		s.uploads.discard(id, session)
		w.Header().Set("X-Goog-Upload-Status", "cancelled")
		w.WriteHeader(http.StatusOK)
		return
	case commands["query"]:
		w.Header().Set("X-Goog-Upload-Status", "active")
		w.Header().Set("X-Goog-Upload-Size-Received", strconv.FormatInt(session.received, 10))
		w.WriteHeader(http.StatusOK)
		return
	case !commands["upload"] && !commands["finalize"]:
		writeGeminiUploadError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "X-Goog-Upload-Command must contain upload, finalize, query or cancel", "active")
		return
	}
	if offset := strings.TrimSpace(r.Header.Get("X-Goog-Upload-Offset")); commands["upload"] && offset != "" && offset != strconv.FormatInt(session.received, 10) {
		writeGeminiUploadError(w, http.StatusBadRequest, "INVALID_ARGUMENT", fmt.Sprintf("X-Goog-Upload-Offset %s does not match the %d bytes received", offset, session.received), "active")
		return
	}
	var content io.Reader = r.Body
	if !commands["upload"] {
		content = http.NoBody
	}
	if !commands["finalize"] || session.buffer != nil {
		if err := bufferGeminiUpload(session, content); err != nil {
			s.uploads.discard(id, session)
			writeGeminiUploadFailure(w, err, "final")
			return
		}
		if !commands["finalize"] {
			w.Header().Set("X-Goog-Upload-Status", "active")
			w.Header().Set("X-Goog-Upload-Size-Received", strconv.FormatInt(session.received, 10))
			w.WriteHeader(http.StatusOK)
			return
		}
		if _, err := session.buffer.Seek(0, io.SeekStart); err != nil {
			s.uploads.discard(id, session)
			writeGeminiUploadError(w, http.StatusInternalServerError, "INTERNAL", err.Error(), "final")
			return
		}
		content = session.buffer
	}
	metadata, err := uploadGeminiFile(aistudio.ContextWithSelectionScope(r.Context(), session.scope), s.service.(aistudio.FileService), session.alias, session.name, session.mime, content, session.share)
	s.uploads.discard(id, session)
	if err != nil {
		if shouldWriteRequestError(r, err) {
			writeGeminiUploadFailure(w, err, "final")
		}
		return
	}
	w.Header().Set("X-Goog-Upload-Status", "final")
	writeJSON(w, http.StatusOK, officialOrder("gemini", map[string]any{"file": geminiFileObject(metadata)}))
}

// bufferGeminiUpload 将分块追加到会话临时文件并校验总大小上限，调用方须持有 session.mu
func bufferGeminiUpload(session *geminiUploadSession, content io.Reader) error {
	if session.buffer == nil {
		buffer, err := os.CreateTemp("", "aistudio2api-upload-*")
		if err != nil {
			return err
		}
		session.buffer = buffer
	}
	written, err := io.Copy(session.buffer, io.LimitReader(content, openAIFileMaxBytes-session.received+1))
	session.received += written
	if err != nil {
		return err
	}
	if session.received > openAIFileMaxBytes {
		return &http.MaxBytesError{Limit: openAIFileMaxBytes}
	}
	return nil
}

// uploadGeminiMultipart 处理元数据与文件内容位于同一 multipart 请求体的上传
func (s *server) uploadGeminiMultipart(w http.ResponseWriter, r *http.Request, service aistudio.FileService) {
	mediaType, parameters, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || !strings.HasPrefix(mediaType, "multipart/") || parameters["boundary"] == "" {
		writeGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "multipart upload requires a multipart Content-Type with boundary")
		return
	}
	reader := multipart.NewReader(r.Body, parameters["boundary"])
	var metadata geminiFileMetadata
	metadataRead := false
	for {
		part, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			writeGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "multipart upload requires file content")
			return
		}
		if err != nil {
			writeGeminiUploadFailure(w, fmt.Errorf("%w: %w", aistudio.ErrInvalidArgument, err), "")
			return
		}
		partType, _, _ := mime.ParseMediaType(part.Header.Get("Content-Type"))
		if !metadataRead && part.FileName() == "" && (partType == "application/json" || part.FormName() == "metadata") {
			metadata, err = readGeminiFileMetadata(part)
			_ = part.Close()
			if err != nil {
				writeGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", err.Error())
				return
			}
			metadataRead = true
			continue
		}
		alias, ok := checkGeminiFileAlias(w, metadata)
		if !ok {
			return
		}
		share, err := uploadShare(r.URL.Query().Get("share"))
		if err == nil {
			err = s.checkShare(share)
		}
		if err != nil {
			writeGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", publicReason(err))
			return
		}
		file, err := uploadGeminiFile(r.Context(), service, alias, geminiUploadName(metadata, part.FileName(), r),
			firstMediaType(part.Header.Get("Content-Type"), r.Header.Get("X-Goog-Upload-Header-Content-Type"), metadata.File.MIMEType), part, share)
		_ = part.Close()
		if err != nil {
			if shouldWriteRequestError(r, err) {
				writeGeminiUploadFailure(w, err, "")
			}
			return
		}
		w.Header().Set("X-Goog-Upload-Status", "final")
		writeJSON(w, http.StatusOK, officialOrder("gemini", map[string]any{"file": geminiFileObject(file)}))
		return
	}
}

// checkGeminiFileAlias 返回元数据中客户端指定的文件 ID，未指定时为空，格式无效时写出错误并返回 false
func checkGeminiFileAlias(w http.ResponseWriter, metadata geminiFileMetadata) (string, bool) {
	alias := strings.TrimPrefix(strings.TrimSpace(metadata.File.Name), "files/")
	if alias != "" && !geminiFileAliasPattern.MatchString(alias) {
		writeGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", fmt.Sprintf("file.name %q must contain 1 to 40 lowercase letters, digits or dashes and cannot begin or end with a dash", metadata.File.Name))
		return "", false
	}
	return alias, true
}

// uploadGeminiFile 上传文件内容并返回文件元数据，未声明具体类型时按内容识别，alias 为客户端指定的文件 ID，share 为 nil 时按设置分享
func uploadGeminiFile(ctx context.Context, service aistudio.FileService, alias string, name string, mimeType string, content io.Reader, share *bool) (aistudio.FileMetadata, error) {
	mediaType, stream, err := multipartStreamMIME(content, mimeType, name)
	if err != nil {
		var maxBytes *http.MaxBytesError
		if errors.As(err, &maxBytes) {
			return aistudio.FileMetadata{}, err
		}
		return aistudio.FileMetadata{}, fmt.Errorf("%w: %w", aistudio.ErrInvalidArgument, err)
	}
	ref, err := service.UploadFile(ctx, aistudio.UploadRequest{
		Alias: alias, Name: name, MIME: mediaType, Purpose: defaultFilePurpose, Size: -1, MaxSize: openAIFileMaxBytes, Reader: stream,
		ExpiresAfter: geminiFileRetention, Share: share,
	})
	if err != nil {
		return aistudio.FileMetadata{}, err
	}
	return service.FileMetadata(ctx, ref.ID)
}

// readGeminiFileMetadata 读取创建文件请求的元数据，请求体为空时返回空元数据
func readGeminiFileMetadata(body io.Reader) (geminiFileMetadata, error) {
	var metadata geminiFileMetadata
	raw, err := io.ReadAll(io.LimitReader(body, openAIFileFieldMaxBytes+1))
	if err != nil {
		return metadata, err
	}
	if int64(len(raw)) > openAIFileFieldMaxBytes {
		return metadata, errors.New("file metadata exceeds 64 KB")
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return metadata, nil
	}
	raw, err = geminiCamelKeys(doubleQuotedJSON(raw))
	if err == nil {
		err = json.Unmarshal(raw, &metadata)
	}
	if err != nil {
		return metadata, fmt.Errorf("file metadata: %w", err)
	}
	return metadata, nil
}

// doubleQuotedJSON 把 Google API 请求体接受的单引号字符串改写为 JSON 双引号字符串
func doubleQuotedJSON(raw []byte) []byte {
	if !bytes.ContainsRune(raw, '\'') {
		return raw
	}
	converted := make([]byte, 0, len(raw)+8)
	var quote byte
	for index := 0; index < len(raw); index++ {
		char := raw[index]
		switch {
		case quote == 0:
			if char == '\'' || char == '"' {
				quote = char
				char = '"'
			}
			converted = append(converted, char)
		case char == '\\' && index+1 < len(raw):
			index++
			if quote == '\'' && raw[index] == '\'' {
				converted = append(converted, '\'')
			} else {
				converted = append(converted, char, raw[index])
			}
		case char == quote:
			quote = 0
			converted = append(converted, '"')
		case char == '"':
			converted = append(converted, '\\', '"')
		default:
			converted = append(converted, char)
		}
	}
	return converted
}

// geminiUploadName 按 displayName、文件段名、X-Goog-Upload-File-Name 顺序取文件名，全空时回退为 "file"
func geminiUploadName(metadata geminiFileMetadata, filename string, r *http.Request) string {
	for _, name := range []string{metadata.File.DisplayName, filename, r.Header.Get("X-Goog-Upload-File-Name")} {
		if name = strings.TrimSpace(name); name != "" {
			return name
		}
	}
	return "file"
}

func firstMediaType(values ...string) string {
	for _, value := range values {
		if mediaType := declaredMediaType(value); mediaType != "" {
			return mediaType
		}
	}
	return ""
}

func writeGeminiUploadError(w http.ResponseWriter, status int, statusName string, message string, uploadStatus string) {
	w.Header().Set("X-Goog-Upload-Status", uploadStatus)
	writeGeminiError(w, status, statusName, message)
}

// writeGeminiUploadFailure 按上传失败原因写入错误，超过文件大小上限时为 413，uploadStatus 非空时同时写入 X-Goog-Upload-Status
func writeGeminiUploadFailure(w http.ResponseWriter, err error, uploadStatus string) {
	status, statusName := statusFromError(err), geminiErrorStatus(err)
	var maxBytes *http.MaxBytesError
	if errors.As(err, &maxBytes) || status == http.StatusRequestEntityTooLarge {
		status, statusName = http.StatusRequestEntityTooLarge, "INVALID_ARGUMENT"
	}
	if uploadStatus != "" {
		w.Header().Set("X-Goog-Upload-Status", uploadStatus)
	}
	writeGeminiError(w, status, statusName, publicReason(err))
	setAccessLogResponseError(w, err.Error())
}

// requestOrigin 返回客户端访问本服务使用的协议、主机与反向代理的子目录
func requestOrigin(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if forwarded := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")); forwarded != "" {
		scheme = forwarded
	}
	return scheme + "://" + r.Host + forwardedPrefix(r)
}

// forwardedPrefix 返回反向代理或子目录下的管理页面以 X-Forwarded-Prefix 声明的子目录，以 / 开头、不以 / 结尾，部署在根路径时为空
func forwardedPrefix(r *http.Request) string {
	prefix, _, _ := strings.Cut(r.Header.Get("X-Forwarded-Prefix"), ",")
	if prefix = strings.Trim(prefix, "/ "); prefix == "" {
		return ""
	}
	return "/" + prefix
}

// handleGeminiFileGet 返回上传文件的 File 资源，files/{name}:download 返回文件内容
func (s *server) handleGeminiFileGet(w http.ResponseWriter, r *http.Request) {
	service, ok := s.service.(aistudio.FileService)
	if !ok {
		writeGeminiError(w, http.StatusBadRequest, "FAILED_PRECONDITION", "file metadata is unavailable")
		return
	}
	if name, download := strings.CutSuffix(r.PathValue("file"), ":download"); download {
		s.handleGeminiFileDownload(w, r, service, name)
		return
	}
	driveID, ok, err := geminiFileDriveID(r.Context(), service, r.PathValue("file"))
	if err != nil {
		writeGeminiFileError(w, r, err)
		return
	}
	if !ok {
		writeGeminiFileNotFound(w, r.PathValue("file"))
		return
	}
	metadata, err := service.FileMetadata(r.Context(), driveID)
	if err != nil {
		writeGeminiFileError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, officialOrder("gemini", geminiFileObject(metadata)))
}

// handleGeminiFileURIGet 兼容官方 Python SDK 对非 https 文件 URI 拼出的 files/<uri> 路径
// 取路径中最后一个 /files/ 之后的文件名转交 handleGeminiFileGet
func (s *server) handleGeminiFileURIGet(w http.ResponseWriter, r *http.Request) {
	uri := r.PathValue("uri")
	index := strings.LastIndex(uri, "/files/")
	if index < 0 {
		writeGeminiFileNotFound(w, uri)
		return
	}
	r.SetPathValue("file", uri[index+len("/files/"):])
	s.handleGeminiFileGet(w, r)
}

func (s *server) handleGeminiFileDownload(w http.ResponseWriter, r *http.Request, service aistudio.FileService, name string) {
	driveID, ok, err := geminiFileDriveID(r.Context(), service, name)
	if err != nil {
		writeGeminiFileError(w, r, err)
		return
	}
	if !ok {
		writeGeminiFileNotFound(w, name)
		return
	}
	media, err := service.DownloadFile(r.Context(), driveID)
	if err != nil {
		writeGeminiFileError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", cmp.Or(strings.TrimSpace(media.MIME), "application/octet-stream"))
	writeMediaStream(w, r, media.Body, media.Size)
}

func (s *server) handleGeminiFileDelete(w http.ResponseWriter, r *http.Request) {
	service, ok := s.service.(aistudio.FileService)
	if !ok {
		writeGeminiError(w, http.StatusBadRequest, "FAILED_PRECONDITION", "file deletion is unavailable")
		return
	}
	driveID, ok, err := geminiFileDriveID(r.Context(), service, r.PathValue("file"))
	if err != nil {
		writeGeminiFileError(w, r, err)
		return
	}
	if !ok {
		writeGeminiFileNotFound(w, r.PathValue("file"))
		return
	}
	if err := service.DeleteFile(r.Context(), driveID); err != nil {
		writeGeminiFileError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{})
}

// handleGeminiFileList 分页列出上传文件，默认每页 10 条、上限 100 条
func (s *server) handleGeminiFileList(w http.ResponseWriter, r *http.Request) {
	service, ok := s.service.(aistudio.FileService)
	if !ok {
		writeGeminiError(w, http.StatusBadRequest, "FAILED_PRECONDITION", "file listing is unavailable")
		return
	}
	files, err := service.ListFiles(r.Context())
	if err != nil {
		if shouldWriteRequestError(r, err) {
			writeGeminiRequestError(w, err)
		}
		return
	}
	page, next, err := geminiPage(r.URL.Query(), files, 10, 100)
	if err != nil {
		writeGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", err.Error())
		return
	}
	objects := make([]geminiFileResource, 0, len(page))
	for _, file := range page {
		objects = append(objects, geminiFileObject(file))
	}
	body := map[string]any{"files": objects}
	if next != "" {
		body["nextPageToken"] = next
	}
	writeJSON(w, http.StatusOK, officialOrder("gemini", body))
}

func firstQueryValue(query url.Values, names ...string) string {
	for _, name := range names {
		if value := query.Get(name); value != "" {
			return value
		}
	}
	return ""
}

func writeGeminiFileError(w http.ResponseWriter, r *http.Request, err error) {
	if !shouldWriteRequestError(r, err) {
		return
	}
	if errors.Is(err, aistudio.ErrResourceNotFound) {
		writeGeminiFileNotFound(w, r.PathValue("file"))
		return
	}
	writeGeminiRequestError(w, err)
}

func writeGeminiFileNotFound(w http.ResponseWriter, name string) {
	writeGeminiError(w, http.StatusNotFound, "NOT_FOUND", fmt.Sprintf("file %q was not found", strings.TrimPrefix(name, "files/")))
}
