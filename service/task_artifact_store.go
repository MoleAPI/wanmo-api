package service

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/aimark"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/gin-gonic/gin"
)

// StoredArtifactRef contains only server-generated storage identity.
type StoredArtifactRef struct {
	OwnerID   int
	TaskID    string
	ExpiresAt int64
	Backend   string
	Bucket    string
	ObjectKey string
	MimeType  string
	Size      int64
}

// TaskArtifactStore is the persistence boundary for generated artifact bytes.
// types.TaskArtifact is re-exported by relay/channel as channel.TaskArtifact.
type TaskArtifactStore interface {
	Enabled() bool
	Resolve(task *model.Task, artifactKey string) (*StoredArtifactRef, error)
	Persist(ctx context.Context, task *model.Task, artifact types.TaskArtifact, content io.Reader) (*StoredArtifactRef, error)
	Serve(c *gin.Context, task *model.Task, ref *StoredArtifactRef) error
	Delete(context.Context, *model.Task, string) error
	Presign(context.Context, *model.Task, *StoredArtifactRef) (string, error)
}

var ErrTaskArtifactStoreDisabled = errors.New("task artifact store is disabled")

var storedArtifactKeyPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._~-]{0,127}$`)

type disabledArtifactStore struct{}

func (disabledArtifactStore) Enabled() bool {
	return false
}

func (disabledArtifactStore) Resolve(*model.Task, string) (*StoredArtifactRef, error) {
	return nil, nil
}

func (disabledArtifactStore) Persist(context.Context, *model.Task, types.TaskArtifact, io.Reader) (*StoredArtifactRef, error) {
	return nil, ErrTaskArtifactStoreDisabled
}

func (disabledArtifactStore) Serve(*gin.Context, *model.Task, *StoredArtifactRef) error {
	return ErrTaskArtifactStoreDisabled
}

func (disabledArtifactStore) Delete(context.Context, *model.Task, string) error {
	return ErrTaskArtifactStoreDisabled
}
func (disabledArtifactStore) Presign(context.Context, *model.Task, *StoredArtifactRef) (string, error) {
	return "", ErrTaskArtifactStoreDisabled
}

var taskArtifactStore TaskArtifactStore = &disabledArtifactStore{}

var artifactStoreOnce sync.Once
var artifactStoreDegraded atomic.Bool

func GetTaskArtifactStore() TaskArtifactStore {
	artifactStoreOnce.Do(func() {
		cfg := system_setting.LoadTaskArtifactStoreConfig()
		artifactStoreDegraded.Store(cfg.Degraded)
		if cfg.Mode != system_setting.TaskArtifactStoreModeS3 {
			return
		}
		store, err := newConfiguredTaskArtifactStore(cfg)
		if err != nil {
			artifactStorageFailure()
			return
		}
		taskArtifactStore = store
	})
	return taskArtifactStore
}

func TaskArtifactStoreDegraded() bool { GetTaskArtifactStore(); return artifactStoreDegraded.Load() }
func artifactStorageFailure() {
	artifactStoreDegraded.Store(true)
	common.SysError("task artifact storage degraded; using upstream proxy (details redacted)")
}

// The manifest lives in the same private bucket, avoiding a second persistence bus
// and database schema changes. Its key is owner-scoped and never returned publicly.
type artifactS3API interface {
	PutObject(context.Context, *s3.PutObjectInput, ...func(*s3.Options)) (*s3.PutObjectOutput, error)
	GetObject(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error)
	HeadObject(context.Context, *s3.HeadObjectInput, ...func(*s3.Options)) (*s3.HeadObjectOutput, error)
	DeleteObject(context.Context, *s3.DeleteObjectInput, ...func(*s3.Options)) (*s3.DeleteObjectOutput, error)
}
type s3ArtifactStore struct {
	cfg    system_setting.TaskArtifactStoreConfig
	client artifactS3API
	slots  chan struct{}
	mu     sync.Mutex
	users  map[int]int
}

func newS3ArtifactStore(cfg system_setting.TaskArtifactStoreConfig, client artifactS3API) *s3ArtifactStore {
	return &s3ArtifactStore{cfg: cfg, client: client, slots: make(chan struct{}, cfg.Concurrency), users: make(map[int]int)}
}
func (*s3ArtifactStore) Enabled() bool { return true }
func (s *s3ArtifactStore) manifestKey(task *model.Task, key string) string {
	return strings.Trim(s.cfg.S3Prefix, "/") + fmt.Sprintf("/refs/%x", sha256.Sum256([]byte(fmt.Sprintf("%d:%d:%s:%s", task.UserId, task.ID, task.TaskID, key))))
}
func (s *s3ArtifactStore) Resolve(task *model.Task, key string) (*StoredArtifactRef, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(s.cfg.S3Bucket), Key: aws.String(s.manifestKey(task, key))})
	if err != nil {
		var api smithy.APIError
		if errors.As(err, &api) && (api.ErrorCode() == "NoSuchKey" || api.ErrorCode() == "NotFound") {
			return nil, nil
		}
		return nil, err
	}
	defer out.Body.Close()
	data, err := io.ReadAll(io.LimitReader(out.Body, 8193))
	if err != nil || len(data) > 8192 {
		return nil, errors.New("invalid artifact reference")
	}
	var ref StoredArtifactRef
	if common.Unmarshal(data, &ref) != nil || ref.OwnerID != task.UserId || ref.TaskID != task.TaskID || ref.Bucket != s.cfg.S3Bucket || ref.Backend != "s3" || ref.ObjectKey == "" {
		return nil, errors.New("invalid artifact reference")
	}
	if ref.ExpiresAt > time.Now().Unix() {
		_, err = s.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(ref.Bucket), Key: aws.String(ref.ObjectKey)})
		if err != nil {
			var api smithy.APIError
			if errors.As(err, &api) && (api.ErrorCode() == "NoSuchKey" || api.ErrorCode() == "NotFound") {
				return nil, nil
			}
			return nil, err
		}
	}
	return &ref, nil
}
func (s *s3ArtifactStore) Persist(ctx context.Context, task *model.Task, artifact types.TaskArtifact, content io.Reader) (*StoredArtifactRef, error) {
	release, err := s.acquire(task.UserId)
	if err != nil {
		return nil, err
	}
	defer release()
	return s.persist(ctx, task, artifact, content)
}
func (s *s3ArtifactStore) acquire(userID int) (func(), error) {
	select {
	case s.slots <- struct{}{}:
	default:
		return nil, errors.New("artifact store busy")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.users[userID] >= s.cfg.PerUserConcurrency {
		<-s.slots
		return nil, errors.New("artifact user busy")
	}
	s.users[userID]++
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.users[userID]--
		if s.users[userID] == 0 {
			delete(s.users, userID)
		}
		<-s.slots
	}, nil
}
func (s *s3ArtifactStore) persist(ctx context.Context, task *model.Task, artifact types.TaskArtifact, content io.Reader) (*StoredArtifactRef, error) {
	if task.ID <= 0 || task.UserId <= 0 || !storedArtifactKeyPattern.MatchString(artifact.Key) {
		return nil, errors.New("invalid artifact identity")
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(s.cfg.FetchTimeoutSeconds)*time.Second)
	defer cancel()
	limit := s.cfg.ImageMaxBytes
	switch artifact.Type {
	case "video":
		limit = s.cfg.VideoMaxBytes
	case "audio":
		limit = s.cfg.AudioMaxBytes
	case "image":
	default:
		return nil, errors.New("unsupported artifact type")
	}
	// A seekable bounded spool lets the SDK sign and retry without buffering videos in RAM.
	f, err := os.CreateTemp("", "task-artifact-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	digest := sha256.New()
	source := &io.LimitedReader{R: content, N: int64(limit) + 1}
	buffered := bufio.NewReader(source)
	// Validate the original bytes before metadata insertion can shift the sample.
	sample, err := buffered.Peek(512)
	if err != nil && err != io.EOF {
		return nil, err
	}
	if len(sample) == 0 || source.N == 0 {
		return nil, errors.New("artifact size rejected")
	}
	detected := http.DetectContentType(sample)
	mt, _, err := mime.ParseMediaType(artifact.MimeType)
	if err != nil || mt == "" || mt == "application/octet-stream" {
		mt = detected
	}
	lower := strings.ToLower(strings.TrimSpace(string(sample)))
	if ((strings.HasPrefix(detected, "image/") || strings.HasPrefix(detected, "audio/") || strings.HasPrefix(detected, "video/")) && !strings.HasPrefix(detected, artifact.Type+"/")) || !strings.HasPrefix(mt, artifact.Type+"/") || strings.Contains(mt, "svg") || strings.Contains(lower, "<svg") || strings.Contains(lower, "<html") || strings.Contains(lower, "<!doctype") || strings.HasPrefix(detected, "text/") {
		return nil, errors.New("artifact MIME rejected")
	}
	streamMP4 := aimark.IsMP4(sample)
	body := io.Reader(buffered)
	if aimark.IsImage(sample) {
		// Match the proxy's 32 MiB marking bound, even when storage allows larger images.
		const imageMarkMaxBytes = 32 << 20
		data, readErr := io.ReadAll(io.LimitReader(buffered, imageMarkMaxBytes+1))
		if readErr != nil {
			return nil, readErr
		}
		if len(data) <= imageMarkMaxBytes {
			data, _ = aimark.Mark(data)
		}
		body = io.MultiReader(bytes.NewReader(data), buffered)
	}
	output := io.MultiWriter(f, digest)
	if streamMP4 {
		marked := &aimark.MP4Writer{W: output}
		_, err = io.Copy(marked, body)
		if err == nil {
			err = marked.Close()
		}
	} else {
		_, err = io.Copy(output, body)
	}
	if err != nil {
		return nil, err
	}
	n, err := f.Seek(0, io.SeekCurrent)
	if err != nil {
		return nil, err
	}
	if n == 0 || n > int64(limit) || source.N == 0 {
		return nil, errors.New("artifact size rejected")
	}
	if _, err = f.Seek(0, 0); err != nil {
		return nil, err
	}
	base := task.FinishTime
	if base == 0 {
		base = task.CreatedAt
	}
	if base == 0 {
		base = time.Now().Unix()
	}
	expiry := base + int64(s.cfg.RetentionDays)*86400
	if expiry <= time.Now().Unix() {
		return nil, errors.New("artifact expired")
	}
	ttl := "ttl-30d"
	if s.cfg.RetentionDays <= 7 {
		ttl = "ttl-7d"
	}
	ext := "bin"
	switch mt {
	case "image/png":
		ext = "png"
	case "image/jpeg":
		ext = "jpg"
	case "image/webp":
		ext = "webp"
	case "image/gif":
		ext = "gif"
	case "video/mp4", "audio/mp4":
		ext = "mp4"
	case "video/webm", "audio/webm":
		ext = "webm"
	case "audio/mpeg":
		ext = "mp3"
	case "audio/wav", "audio/x-wav":
		ext = "wav"
	case "audio/ogg", "video/ogg":
		ext = "ogg"
	case "audio/flac":
		ext = "flac"
	}
	// Use only internal identity and a MIME allowlist, never provider paths or filenames.
	objectKey := fmt.Sprintf("%s/output/%x/%d/%s/%x.%s", ttl, sha256.Sum256([]byte(fmt.Sprintf("task-artifact-user:%d", task.UserId))), task.ID, artifact.Key, digest.Sum(nil), ext)
	if prefix := strings.Trim(s.cfg.S3Prefix, "/"); prefix != "" {
		objectKey = prefix + "/" + objectKey
	}
	ref := &StoredArtifactRef{Backend: "s3", Bucket: s.cfg.S3Bucket, ObjectKey: objectKey, MimeType: mt, Size: n, OwnerID: task.UserId, TaskID: task.TaskID, ExpiresAt: expiry}
	_, err = s.client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(ref.Bucket), Key: aws.String(ref.ObjectKey), Body: f, ContentLength: aws.Int64(n), ContentType: aws.String(mt), CacheControl: aws.String("private, no-store")})
	if err != nil {
		return nil, err
	}
	data, err := common.Marshal(ref)
	if err != nil {
		return nil, err
	}
	_, err = s.client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(ref.Bucket), Key: aws.String(s.manifestKey(task, artifact.Key)), Body: bytes.NewReader(data), ContentType: aws.String("application/json")})
	if err != nil {
		// A concurrent writer may already reference this content-addressed object; lifecycle cleans orphans.
		return nil, err
	}
	return ref, nil
}
func (s *s3ArtifactStore) Serve(c *gin.Context, task *model.Task, ref *StoredArtifactRef) error {
	c.Header("Cache-Control", "private, no-store")
	c.Header("X-Content-Type-Options", "nosniff")
	if ref.OwnerID != task.UserId || ref.TaskID != task.TaskID {
		c.Status(404)
		return nil
	}
	if ref.ExpiresAt <= time.Now().Unix() {
		c.Status(410)
		return nil
	}
	head, err := s.client.HeadObject(c.Request.Context(), &s3.HeadObjectInput{Bucket: aws.String(ref.Bucket), Key: aws.String(ref.ObjectKey)})
	if err != nil {
		return err
	}
	size := aws.ToInt64(head.ContentLength)
	if size < 0 {
		return errors.New("invalid artifact size")
	}
	start, end := int64(0), size-1
	status := 200
	if value := c.GetHeader("Range"); value != "" {
		var valid bool
		start, end, valid = artifactRange(value, size)
		if !valid {
			c.Header("Content-Range", fmt.Sprintf("bytes */%d", size))
			c.Status(416)
			return nil
		}
		status = 206
	}
	var out *s3.GetObjectOutput
	if c.Request.Method != "HEAD" {
		input := &s3.GetObjectInput{Bucket: aws.String(ref.Bucket), Key: aws.String(ref.ObjectKey)}
		if status == 206 {
			input.Range = aws.String(fmt.Sprintf("bytes=%d-%d", start, end))
		}
		out, err = s.client.GetObject(c.Request.Context(), input)
		if err != nil {
			return err
		}
		defer out.Body.Close()
	}
	c.Header("Content-Type", ref.MimeType)
	c.Header("Accept-Ranges", "bytes")
	c.Header("Content-Length", strconv.FormatInt(end-start+1, 10))
	if status == 206 {
		c.Header("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, size))
	}
	c.Status(status)
	if out != nil {
		_, err = io.CopyN(c.Writer, out.Body, end-start+1)
	}
	return err
}
func artifactRange(value string, size int64) (int64, int64, bool) {
	raw, ok := strings.CutPrefix(value, "bytes=")
	if strings.IndexFunc(raw, func(r rune) bool { return (r < '0' || r > '9') && r != '-' }) >= 0 {
		return 0, 0, false
	}
	if !ok || strings.Contains(raw, ",") || size <= 0 {
		return 0, 0, false
	}
	a, b, ok := strings.Cut(raw, "-")
	if !ok {
		return 0, 0, false
	}
	if a == "" {
		n, err := strconv.ParseInt(b, 10, 64)
		if err != nil || n <= 0 {
			return 0, 0, false
		}
		return max(0, size-n), size - 1, true
	}
	start, err := strconv.ParseInt(a, 10, 64)
	if err != nil || start < 0 || start >= size {
		return 0, 0, false
	}
	end := size - 1
	if b != "" {
		end, err = strconv.ParseInt(b, 10, 64)
		if err != nil || end < start {
			return 0, 0, false
		}
		end = min(end, size-1)
	}
	return start, end, true
}
func (s *s3ArtifactStore) Delete(ctx context.Context, task *model.Task, key string) error {
	ref, err := s.Resolve(task, key)
	if err != nil || ref == nil {
		return err
	}
	if _, err = s.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(ref.Bucket), Key: aws.String(ref.ObjectKey)}); err != nil {
		return err
	}
	_, err = s.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(ref.Bucket), Key: aws.String(s.manifestKey(task, key))})
	return err
}

// FetchTaskArtifact never uses ambient proxies or relaxed operator SSRF settings.
func newTaskArtifactFetchHTTPClient() *http.Client {
	protection := &common.SSRFProtection{ApplyIPFilterForDomain: true, AllowedPorts: []int{80, 443}}
	dialer := &protectedFetchDialer{resolver: net.DefaultResolver, dialContext: (&net.Dialer{Timeout: 30 * time.Second}).DialContext, getProtection: func() (*common.SSRFProtection, bool, error) { return protection, true, nil }}
	transport := &http.Transport{DisableKeepAlives: true, DialContext: dialer.DialContext, TLSHandshakeTimeout: 10 * time.Second, ResponseHeaderTimeout: 30 * time.Second}
	return &http.Client{Transport: transport, Timeout: 10 * time.Minute, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		req.Header = make(http.Header)
		if len(via) >= 5 {
			return errors.New("too many redirects")
		}
		if req.URL.User != nil || req.URL.Fragment != "" {
			return errors.New("artifact URL rejected")
		}
		return protection.ValidateURL(req.URL.String())
	}}
}
func FetchTaskArtifact(ctx context.Context, rawURL string, headers map[string]string) (*http.Response, error) {
	if len(rawURL) > 64<<10 {
		return nil, errors.New("artifact URL rejected")
	}
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.User != nil || parsed.Fragment != "" {
		return nil, errors.New("artifact URL rejected")
	}
	protection := &common.SSRFProtection{ApplyIPFilterForDomain: true, AllowedPorts: []int{80, 443}}
	if err = protection.ValidateURL(rawURL); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, "GET", rawURL, nil)
	if err != nil {
		return nil, err
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp, err := newTaskArtifactFetchHTTPClient().Do(req)
	if err != nil {
		return nil, errors.New("artifact fetch failed")
	}
	if resp.StatusCode != 200 {
		resp.Body.Close()
		return nil, errors.New("artifact fetch failed")
	}
	return resp, nil
}

// MarkTaskArtifactStorageDegraded records a redacted fallback diagnostic.
func MarkTaskArtifactStorageDegraded() { artifactStorageFailure() }

// Presign is opt-in for trusted callers; controlled Serve remains the default.
func (s *s3ArtifactStore) Presign(ctx context.Context, task *model.Task, ref *StoredArtifactRef) (string, error) {
	if ref.OwnerID != task.UserId || ref.TaskID != task.TaskID {
		return "", errors.New("artifact not found")
	}
	ttl := min(time.Duration(s.cfg.S3PresignTTLSeconds)*time.Second, time.Until(time.Unix(ref.ExpiresAt, 0)))
	if ttl < time.Second {
		return "", errors.New("artifact expired")
	}
	client, ok := s.client.(*s3.Client)
	if !ok {
		return "", errors.New("presign unavailable")
	}
	out, err := s3.NewPresignClient(client).PresignGetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(ref.Bucket), Key: aws.String(ref.ObjectKey), ResponseCacheControl: aws.String("private, no-store")}, func(o *s3.PresignOptions) { o.Expires = ttl })
	if err != nil {
		return "", err
	}
	return out.URL, nil
}

// StoreFinishedTaskArtifactsFunc is installed by the controller, which owns
// artifact projection. The bounded queue runs after task settlement.
var StoreFinishedTaskArtifactsFunc func(*model.Task)
var finishedArtifactQueue = make(chan *model.Task, 32)
var finishedArtifactWorker sync.Once

// QueueFinishedTaskArtifacts schedules best-effort storage after settlement.
func QueueFinishedTaskArtifacts(task *model.Task) {
	if task == nil || task.Status != model.TaskStatusSuccess || !task.ResultRetrievable() || !GetTaskArtifactStore().Enabled() {
		return
	}
	finishedArtifactWorker.Do(func() {
		for range 4 {
			go func() {
				for task := range finishedArtifactQueue {
					func() {
						defer func() {
							if recover() != nil {
								artifactStorageFailure()
							}
						}()
						if StoreFinishedTaskArtifactsFunc != nil {
							StoreFinishedTaskArtifactsFunc(task)
						}
					}()
				}
			}()
		}
	})
	snapshot := *task
	privateData, err := common.Marshal(task.PrivateData)
	if err != nil {
		return
	}
	if common.Unmarshal(privateData, &snapshot.PrivateData) != nil {
		return
	}
	snapshot.Data = append(snapshot.Data[:0:0], task.Data...)
	select {
	case finishedArtifactQueue <- &snapshot:
	default:
		artifactStorageFailure()
	}
}

// FetchAndPersistTaskArtifact applies transfer limits before opening the source.
func FetchAndPersistTaskArtifact(ctx context.Context, task *model.Task, artifact types.TaskArtifact, rawURL string, headers map[string]string) (*StoredArtifactRef, error) {
	store, ok := GetTaskArtifactStore().(*s3ArtifactStore)
	if !ok {
		return nil, ErrTaskArtifactStoreDisabled
	}
	release, err := store.acquire(task.UserId)
	if err != nil {
		return nil, err
	}
	defer release()
	ctx, cancel := context.WithTimeout(ctx, time.Duration(store.cfg.FetchTimeoutSeconds)*time.Second)
	defer cancel()
	resp, err := FetchTaskArtifact(ctx, rawURL, headers)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if artifact.MimeType == "" {
		artifact.MimeType = resp.Header.Get("Content-Type")
	}
	return store.persist(ctx, task, artifact, resp.Body)
}

func newConfiguredTaskArtifactStore(cfg system_setting.TaskArtifactStoreConfig) (TaskArtifactStore, error) {
	client := s3.NewFromConfig(aws.Config{Region: cfg.S3Region, Credentials: credentials.NewStaticCredentialsProvider(cfg.S3AccessKey, cfg.S3SecretKey, ""), RetryMaxAttempts: 1}, func(o *s3.Options) { o.BaseEndpoint = aws.String(cfg.S3Endpoint); o.UsePathStyle = true })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(cfg.S3Bucket)}); err != nil {
		return nil, err
	}
	return newS3ArtifactStore(cfg, client), nil
}
