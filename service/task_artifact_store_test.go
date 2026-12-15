package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/aimark"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDisabledTaskArtifactStoreHasNoStorageBehavior(t *testing.T) {
	store := GetTaskArtifactStore()
	require.NotNil(t, store)
	assert.False(t, store.Enabled())

	task := &model.Task{TaskID: "task-disabled-store"}
	ref, err := store.Resolve(task, "video")
	require.NoError(t, err)
	assert.Nil(t, ref)

	ref, err = store.Persist(t.Context(), task, types.TaskArtifact{Key: "video", Type: "video"}, strings.NewReader("content"))
	assert.Nil(t, ref)
	assert.ErrorIs(t, err, ErrTaskArtifactStoreDisabled)
	assert.ErrorIs(t, store.Serve(&gin.Context{}, task, &StoredArtifactRef{Backend: "s3"}), ErrTaskArtifactStoreDisabled)
	assert.Same(t, store, GetTaskArtifactStore())
}

var _ TaskArtifactStore = disabledArtifactStore{}

type fakeArtifactS3 struct {
	objects       map[string][]byte
	fail          error
	failManifest  bool
	streamFailure bool
	gets          int
	heads         int
}

func (f *fakeArtifactS3) PutObject(ctx context.Context, in *s3.PutObjectInput, _ ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	if f.fail != nil {
		return nil, f.fail
	}
	if f.failManifest && strings.Contains(*in.Key, "/refs/") {
		return nil, errors.New("manifest write failed")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(in.Body)
	if err != nil {
		return nil, err
	}
	f.objects[*in.Key] = data
	return &s3.PutObjectOutput{}, nil
}
func (f *fakeArtifactS3) GetObject(ctx context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	f.gets++
	if f.fail != nil {
		return nil, f.fail
	}
	data, ok := f.objects[*in.Key]
	if !ok {
		return nil, &smithy.GenericAPIError{Code: "NoSuchKey"}
	}
	if in.Range != nil {
		switch *in.Range {
		case "bytes=1-3":
			data = data[1:4]
		case "bytes=6-7":
			data = data[6:8]
		default:
			return nil, errors.New("unexpected range")
		}
	}
	var body io.Reader = bytes.NewReader(data)
	if f.streamFailure {
		body = io.MultiReader(bytes.NewReader(data[:1]), artifactBrokenReader{})
	}
	return &s3.GetObjectOutput{Body: io.NopCloser(body), ContentLength: aws.Int64(int64(len(data)))}, nil
}
func (f *fakeArtifactS3) HeadObject(_ context.Context, in *s3.HeadObjectInput, _ ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	f.heads++
	if f.fail != nil {
		return nil, f.fail
	}
	data, ok := f.objects[*in.Key]
	if !ok {
		return nil, &smithy.GenericAPIError{Code: "NotFound"}
	}
	return &s3.HeadObjectOutput{ContentLength: aws.Int64(int64(len(data)))}, nil
}
func (f *fakeArtifactS3) DeleteObject(_ context.Context, in *s3.DeleteObjectInput, _ ...func(*s3.Options)) (*s3.DeleteObjectOutput, error) {
	if f.fail != nil {
		return nil, f.fail
	}
	delete(f.objects, *in.Key)
	return &s3.DeleteObjectOutput{}, nil
}

type artifactBrokenReader struct{}

func (artifactBrokenReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func TestS3ArtifactLifecycle(t *testing.T) {
	cfg := system_setting.TaskArtifactStoreConfig{S3Bucket: "artifacts", S3Prefix: "tasks", RetentionDays: 7, MaxRetentionDays: 30, ImageMaxBytes: 25 << 20, VideoMaxBytes: 500 << 20, AudioMaxBytes: 100 << 20, Concurrency: 4, PerUserConcurrency: 1, FetchTimeoutSeconds: 600}
	fake := &fakeArtifactS3{objects: make(map[string][]byte)}
	store := newS3ArtifactStore(cfg, fake)
	task := &model.Task{ID: 17, UserId: 8, TaskID: "unique-private-task-id", Status: model.TaskStatusSuccess, Quota: 123, FinishTime: time.Now().Unix()}
	artifact := types.TaskArtifact{Key: "image", Type: "image", MimeType: "image/png"}
	data := []byte{137, 80, 78, 71, 13, 10, 26, 10}
	ref, err := store.Persist(t.Context(), task, artifact, bytes.NewReader(data))
	require.NoError(t, err)
	require.NotNil(t, ref)
	assert.NotContains(t, ref.ObjectKey, task.TaskID)
	assert.Equal(t, fmt.Sprintf("tasks/ttl-7d/output/%x/17/image/%x.png", sha256.Sum256([]byte("task-artifact-user:8")), sha256.Sum256(data)), ref.ObjectKey)
	assert.Equal(t, task.FinishTime+7*86400, ref.ExpiresAt)
	resolved, err := store.Resolve(task, "image")
	require.NoError(t, err)
	assert.Equal(t, ref, resolved)
	fake.failManifest = true
	_, err = store.Persist(t.Context(), task, artifact, bytes.NewReader(data))
	require.ErrorContains(t, err, "manifest write failed")
	fake.failManifest = false
	resolved, err = store.Resolve(task, "image")
	require.NoError(t, err)
	assert.Equal(t, ref, resolved, "a failed retry must preserve previously referenced content")
	for _, tc := range []struct {
		method, ran  string
		status       int
		body         []byte
		contentRange string
	}{
		{"GET", "", 200, data, ""}, {"HEAD", "", 200, nil, ""}, {"GET", "bytes=1-3", 206, data[1:4], "bytes 1-3/8"}, {"GET", "bytes=-2", 206, data[6:8], "bytes 6-7/8"}, {"GET", "bytes=8-", 416, nil, "bytes */8"}, {"GET", "bytes=0-1,3-4", 416, nil, "bytes */8"},
	} {
		t.Run(tc.method+tc.ran, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(tc.method, "/", nil)
			c.Request.Header.Set("Range", tc.ran)
			before := fake.gets
			require.NoError(t, store.Serve(c, task, ref))
			c.Writer.WriteHeaderNow()
			assert.Equal(t, tc.status, w.Code)
			assert.Equal(t, tc.body, w.Body.Bytes())
			assert.Equal(t, tc.contentRange, w.Header().Get("Content-Range"))
			assert.Equal(t, "private, no-store", w.Header().Get("Cache-Control"))
			assert.Equal(t, "nosniff", w.Header().Get("X-Content-Type-Options"))
			if tc.method == "HEAD" {
				assert.Equal(t, before, fake.gets)
				assert.Equal(t, "8", w.Header().Get("Content-Length"))
			}
		})
	}
	other := *task
	other.UserId++
	missing, err := store.Resolve(&other, "image")
	require.NoError(t, err)
	assert.Nil(t, missing)
	for _, tc := range []struct {
		task   *model.Task
		ref    StoredArtifactRef
		status int
	}{{&other, *ref, 404}, {task, func() StoredArtifactRef { r := *ref; r.ExpiresAt = time.Now().Unix() - 1; return r }(), 410}} {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest("GET", "/", nil)
		require.NoError(t, store.Serve(c, tc.task, &tc.ref))
		c.Writer.WriteHeaderNow()
		assert.Equal(t, tc.status, w.Code)
	}
	for _, failure := range []error{&smithy.GenericAPIError{Code: "AccessDenied"}, context.DeadlineExceeded} {
		fake.fail = failure
		_, err = store.Persist(t.Context(), task, artifact, bytes.NewReader(data))
		require.ErrorIs(t, err, failure)
		_, err = store.Resolve(task, "image")
		require.ErrorIs(t, err, failure)
	}
	fake.fail = nil
	fake.streamFailure = true
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("GET", "/", nil)
	assert.ErrorIs(t, store.Serve(c, task, ref), io.ErrUnexpectedEOF)
	fake.streamFailure = false
	_, err = store.Persist(t.Context(), task, artifact, artifactBrokenReader{})
	assert.ErrorIs(t, err, io.ErrUnexpectedEOF)
	for _, body := range []string{"<html>bad</html>", "<svg xmlns='http://www.w3.org/2000/svg'/>", "<!DOCTYPE html>bad"} {
		_, err = store.Persist(t.Context(), task, artifact, strings.NewReader(body))
		require.ErrorContains(t, err, "MIME")
	}
	store.cfg.ImageMaxBytes = 3
	_, err = store.Persist(t.Context(), task, artifact, bytes.NewReader(data))
	require.ErrorContains(t, err, "size")
	store.cfg.ImageMaxBytes = 25 << 20
	release, err := store.acquire(task.UserId)
	require.NoError(t, err)
	_, err = store.Persist(t.Context(), task, artifact, bytes.NewReader(data))
	assert.ErrorContains(t, err, "busy")
	release()
	oldTask := *task
	oldTask.FinishTime = time.Now().Add(-8 * 24 * time.Hour).Unix()
	_, err = store.Persist(t.Context(), &oldTask, artifact, bytes.NewReader(data))
	require.ErrorContains(t, err, "expired")
	releases := make([]func(), 0, 4)
	for i := range 4 {
		release, err := store.acquire(100 + i)
		require.NoError(t, err)
		releases = append(releases, release)
	}
	_, err = store.acquire(200)
	require.ErrorContains(t, err, "busy")
	for _, release := range releases {
		release()
	}
	require.NoError(t, store.Delete(t.Context(), task, "image"))
	assert.Empty(t, fake.objects)
	assert.Equal(t, model.TaskStatus(model.TaskStatusSuccess), task.Status)
	assert.Equal(t, 123, task.Quota)
	// A manifest whose object was removed by a lifecycle rule falls back upstream.
	ref, err = store.Persist(t.Context(), task, artifact, bytes.NewReader(data))
	require.NoError(t, err)
	delete(fake.objects, ref.ObjectKey)
	missing, err = store.Resolve(task, "image")
	require.NoError(t, err)
	assert.Nil(t, missing)
}

func TestS3ArtifactObjectKeyContract(t *testing.T) {
	data := []byte{137, 80, 78, 71, 13, 10, 26, 10}
	for _, tc := range []struct {
		days                   int
		prefix, ttl, mime, ext string
	}{
		{7, "tasks/", "ttl-7d", "image/png", "png"},
		{30, "", "ttl-30d", "image/png", "png"},
		{8, "tasks", "ttl-30d", "image/x-unknown", "bin"},
	} {
		store := newS3ArtifactStore(system_setting.TaskArtifactStoreConfig{S3Bucket: "artifacts", S3Prefix: tc.prefix, RetentionDays: tc.days, ImageMaxBytes: 1024, Concurrency: 1, PerUserConcurrency: 1, FetchTimeoutSeconds: 10}, &fakeArtifactS3{objects: make(map[string][]byte)})
		task := &model.Task{ID: 17, UserId: 8, TaskID: "provider/path?secret", FinishTime: time.Now().Unix()}
		artifact := types.TaskArtifact{Key: "image-1", Type: "image", MimeType: tc.mime}
		ref, err := store.Persist(t.Context(), task, artifact, bytes.NewReader(data))
		require.NoError(t, err)
		prefix := strings.Trim(tc.prefix, "/")
		if prefix != "" {
			prefix += "/"
		}
		assert.Equal(t, fmt.Sprintf("%s%s/output/%x/17/image-1/%x.%s", prefix, tc.ttl, sha256.Sum256([]byte("task-artifact-user:8")), sha256.Sum256(data), tc.ext), ref.ObjectKey)
		retry, err := store.Persist(t.Context(), task, artifact, bytes.NewReader(data))
		require.NoError(t, err)
		assert.Equal(t, ref.ObjectKey, retry.ObjectKey)
		for _, key := range []string{"", "../image", "image/path", "image?token", ".", ".."} {
			artifact.Key = key
			_, err := store.Persist(t.Context(), task, artifact, bytes.NewReader(data))
			require.ErrorContains(t, err, "identity")
		}
	}
}
func TestArtifactFetchRejectsPrivateTargets(t *testing.T) {
	for _, url := range []string{"http://127.0.0.1/a", "http://169.254.169.254/latest/meta-data", "http://[::1]/", "file:///etc/passwd", "http://user:pass@example.com/"} {
		_, err := FetchTaskArtifact(t.Context(), url, nil)
		require.Error(t, err)
	}
}

func TestArtifactRangeBoundaries(t *testing.T) {
	for _, tc := range []struct {
		value      string
		start, end int64
		ok         bool
	}{{"bytes=0-", 0, 7, true}, {"bytes=2-99", 2, 7, true}, {"bytes=-99", 0, 7, true}, {"bytes=5-2", 0, 0, false}, {"bytes=-0", 0, 0, false}, {"items=0-1", 0, 0, false}, {"bytes=99999999999999999999-", 0, 0, false}} {
		a, b, ok := artifactRange(tc.value, 8)
		assert.Equal(t, tc.ok, ok, tc.value)
		if ok {
			assert.Equal(t, tc.start, a)
			assert.Equal(t, tc.end, b)
		}
	}
}

type artifactTestTransport func(*http.Request) (*http.Response, error)

func (f artifactTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestArtifactRedirectAndDNSProtection(t *testing.T) {
	for _, target := range []string{"http://127.0.0.1/secret", "http://169.254.169.254/", "http://8.8.4.4/media"} {
		client := newTaskArtifactFetchHTTPClient()
		calls := 0
		client.Transport = artifactTestTransport(func(req *http.Request) (*http.Response, error) {
			calls++
			if calls == 1 {
				return &http.Response{StatusCode: 302, Header: http.Header{"Location": []string{target}}, Body: http.NoBody, Request: req}, nil
			}
			assert.Empty(t, req.Header.Get("Authorization"))
			assert.Empty(t, req.Header.Get("X-Api-Key"))
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: http.NoBody, Request: req}, nil
		})
		req, err := http.NewRequestWithContext(t.Context(), "GET", "http://8.8.8.8/media", nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "secret")
		req.Header.Set("X-Api-Key", "secret")
		resp, err := client.Do(req)
		if target == "http://8.8.4.4/media" {
			require.NoError(t, err)
			resp.Body.Close()
			assert.Equal(t, 2, calls)
		} else {
			require.Error(t, err)
			assert.Equal(t, 1, calls)
		}
	}
	dialed := false
	d := protectedFetchDialer{resolver: staticSSRFResolver{"rebound.example": {{IP: net.ParseIP("127.0.0.1")}}}, dialContext: func(context.Context, string, string) (net.Conn, error) {
		dialed = true
		return nil, errors.New("unexpected dial")
	}, getProtection: staticProtection(&common.SSRFProtection{ApplyIPFilterForDomain: true})}
	_, err := d.DialContext(t.Context(), "tcp", "rebound.example:443")
	require.Error(t, err)
	assert.False(t, dialed)
}

func TestArtifactS3SDKAndStartupFailure(t *testing.T) {
	objects := make(map[string][]byte)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Contains(t, r.Header.Get("Authorization"), "AWS4-HMAC-SHA256")
		if r.URL.Path == "/artifacts" || r.URL.Path == "/artifacts/" {
			w.WriteHeader(200)
			return
		}
		switch r.Method {
		case "PUT":
			data, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			objects[r.URL.Path] = data
			w.WriteHeader(200)
		case "HEAD", "GET":
			data, ok := objects[r.URL.Path]
			if !ok {
				w.Header().Set("Content-Type", "application/xml")
				w.WriteHeader(404)
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			if r.Method == "GET" {
				_, _ = w.Write(data)
			}
		case "DELETE":
			delete(objects, r.URL.Path)
			w.WriteHeader(204)
		default:
			w.WriteHeader(405)
		}
	}))
	defer server.Close()
	cfg := system_setting.TaskArtifactStoreConfig{S3Endpoint: server.URL, S3Bucket: "artifacts", S3Region: "auto", S3AccessKey: "test-only", S3SecretKey: "test-only", S3Prefix: "tasks", RetentionDays: 7, ImageMaxBytes: 25 << 20, Concurrency: 4, PerUserConcurrency: 1, FetchTimeoutSeconds: 600, S3PresignTTLSeconds: 900}
	store, err := newConfiguredTaskArtifactStore(cfg)
	require.NoError(t, err)
	task := &model.Task{ID: 1, UserId: 2, TaskID: "sdk-test", FinishTime: time.Now().Unix()}
	ref, err := store.Persist(t.Context(), task, types.TaskArtifact{Key: "image", Type: "image", MimeType: "image/png"}, bytes.NewReader([]byte{137, 80, 78, 71, 13, 10, 26, 10}))
	require.NoError(t, err)
	got, err := store.Resolve(task, "image")
	require.NoError(t, err)
	require.Equal(t, ref, got)
	ref.ExpiresAt = time.Now().Add(60 * time.Second).Unix()
	link, err := store.Presign(t.Context(), task, ref)
	require.NoError(t, err)
	u, err := url.Parse(link)
	require.NoError(t, err)
	ttl, err := strconv.Atoi(u.Query().Get("X-Amz-Expires"))
	require.NoError(t, err)
	assert.Positive(t, ttl)
	assert.LessOrEqual(t, ttl, 60)
	require.NoError(t, store.Delete(t.Context(), task, "image"))
	assert.Empty(t, objects)
	denied := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(403) }))
	defer denied.Close()
	cfg.S3Endpoint = denied.URL
	store, err = newConfiguredTaskArtifactStore(cfg)
	require.Error(t, err)
	assert.Nil(t, store)
}

func TestArtifactFetchCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := FetchTaskArtifact(ctx, "http://8.8.8.8/media", nil)
	require.Error(t, err)
}

// Reject growing read buffers and require disk writes before the source is exhausted.
type artifactStreamingReader struct {
	t        *testing.T
	source   *bytes.Reader
	spoolDir string
	read     int
}

func (r *artifactStreamingReader) Read(p []byte) (int, error) {
	require.LessOrEqual(r.t, len(p), 32<<10)
	if r.read >= 64<<10 {
		files, err := filepath.Glob(filepath.Join(r.spoolDir, "task-artifact-*"))
		require.NoError(r.t, err)
		require.Len(r.t, files, 1)
		info, err := os.Stat(files[0])
		require.NoError(r.t, err)
		require.Positive(r.t, info.Size(), "video must reach disk while the source is still streaming")
	}
	n, err := r.source.Read(p)
	r.read += n
	return n, err
}

func TestS3ArtifactMarksBeforeStorage(t *testing.T) {
	var pngBody bytes.Buffer
	require.NoError(t, png.Encode(&pngBody, image.NewRGBA(image.Rect(0, 0, 2, 2))))
	mp4 := binary.BigEndian.AppendUint32(nil, 24)
	mp4 = append(mp4, "ftypisom\x00\x00\x00\x00isommp42"...)
	mp4 = binary.BigEndian.AppendUint32(mp4, (2<<20)+8)
	mp4 = append(mp4, "mdat"...)
	mp4 = append(mp4, make([]byte, 2<<20)...)
	mp4 = binary.BigEndian.AppendUint32(mp4, 8)
	mp4 = append(mp4, "mfra"...)
	mov := bytes.Clone(mp4)
	copy(mov[8:12], "qt  ")
	for _, tc := range []struct {
		name, kind, mime string
		data             []byte
	}{
		{"PNG", "image", "image/png", pngBody.Bytes()},
		{"MP4", "video", "video/mp4", mp4[:len(mp4)-8]},
		{"fragmented MP4", "video", "video/mp4", mp4},
		{"MOV", "video", "video/quicktime", mov},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spoolDir := t.TempDir()
			for _, key := range []string{"TMP", "TEMP", "TMPDIR"} {
				t.Setenv(key, spoolDir)
			}
			marked, ok := aimark.Mark(tc.data)
			require.True(t, ok)
			require.Contains(t, string(marked), "trainedAlgorithmicMedia")
			if tc.kind == "image" {
				_, err := png.Decode(bytes.NewReader(marked))
				require.NoError(t, err)
			}
			fake := &fakeArtifactS3{objects: make(map[string][]byte)}
			store := newS3ArtifactStore(system_setting.TaskArtifactStoreConfig{S3Bucket: "artifacts", RetentionDays: 7, ImageMaxBytes: 4 << 20, VideoMaxBytes: 4 << 20, Concurrency: 1, PerUserConcurrency: 1, FetchTimeoutSeconds: 10}, fake)
			task := &model.Task{ID: 17, UserId: 8, TaskID: "marked-artifact", FinishTime: time.Now().Unix()}
			artifact := types.TaskArtifact{Key: "output", Type: tc.kind, MimeType: tc.mime}
			for _, input := range [][]byte{tc.data, marked} {
				var reader io.Reader = bytes.NewReader(input)
				if tc.kind == "video" {
					reader = &artifactStreamingReader{t: t, source: bytes.NewReader(input), spoolDir: spoolDir}
				}
				ref, err := store.Persist(t.Context(), task, artifact, reader)
				require.NoError(t, err)
				require.Equal(t, marked, fake.objects[ref.ObjectKey], "store exactly one marker, including on retry with already marked input")
				assert.Equal(t, int64(len(marked)), ref.Size)
				assert.Contains(t, ref.ObjectKey, fmt.Sprintf("/%x.", sha256.Sum256(marked)))
				for _, method := range []string{"GET", "HEAD"} {
					for _, ran := range []string{"", "bytes=1-3"} {
						w := httptest.NewRecorder()
						c, _ := gin.CreateTestContext(w)
						c.Request = httptest.NewRequest(method, "/", nil)
						c.Request.Header.Set("Range", ran)
						before := fake.gets
						require.NoError(t, store.Serve(c, task, ref))
						c.Writer.WriteHeaderNow()
						want := marked
						status := 200
						if ran != "" {
							want = marked[1:4]
							status = 206
							assert.Equal(t, fmt.Sprintf("bytes 1-3/%d", len(marked)), w.Header().Get("Content-Range"))
						}
						assert.Equal(t, status, w.Code)
						assert.Equal(t, strconv.Itoa(len(want)), w.Header().Get("Content-Length"))
						if method == "HEAD" {
							assert.Empty(t, w.Body.Bytes())
							assert.Equal(t, before, fake.gets)
						} else {
							assert.Equal(t, want, w.Body.Bytes())
						}
					}
				}
			}
			for _, limit := range []int{len(tc.data) - 1, len(marked) - 1} {
				fake.objects = make(map[string][]byte)
				store.cfg.ImageMaxBytes, store.cfg.VideoMaxBytes = limit, limit
				_, err := store.Persist(t.Context(), task, artifact, bytes.NewReader(tc.data))
				require.ErrorContains(t, err, "size")
				assert.Empty(t, fake.objects, "reject oversized original or marked content before upload")
			}
			entries, err := os.ReadDir(spoolDir)
			require.NoError(t, err)
			assert.Empty(t, entries)
		})
	}
}

func TestS3ArtifactMarkingBoundsAndFailures(t *testing.T) {
	var pngBody bytes.Buffer
	require.NoError(t, png.Encode(&pngBody, image.NewRGBA(image.Rect(0, 0, 1, 1))))
	cfg := system_setting.TaskArtifactStoreConfig{S3Bucket: "artifacts", RetentionDays: 7, ImageMaxBytes: 34 << 20, VideoMaxBytes: 4 << 20, Concurrency: 1, PerUserConcurrency: 1, FetchTimeoutSeconds: 10}
	fake := &fakeArtifactS3{objects: make(map[string][]byte)}
	store := newS3ArtifactStore(cfg, fake)
	task := &model.Task{ID: 17, UserId: 8, TaskID: "bounded-mark", FinishTime: time.Now().Unix()}
	artifact := types.TaskArtifact{Key: "output", Type: "image", MimeType: "image/png"}
	// A safe, fixed image bound matches the proxy even with a larger storage allowance.
	large := make([]byte, (32<<20)+1)
	copy(large, pngBody.Bytes())
	ref, err := store.Persist(t.Context(), task, artifact, bytes.NewReader(large))
	require.NoError(t, err)
	assert.Equal(t, large, fake.objects[ref.ObjectKey])
	fake.objects = make(map[string][]byte)
	for _, input := range []io.Reader{
		io.MultiReader(bytes.NewReader(pngBody.Bytes()), artifactBrokenReader{}),
		bytes.NewReader(append(bytes.Clone(pngBody.Bytes()), []byte("<html>rejected before adding XMP</html>")...)),
	} {
		_, err := store.Persist(t.Context(), task, artifact, input)
		require.Error(t, err)
		assert.Empty(t, fake.objects)
	}
	artifact.Type, artifact.MimeType = "video", "video/mp4"
	_, err = store.Persist(t.Context(), task, artifact, bytes.NewReader(pngBody.Bytes()))
	require.ErrorContains(t, err, "MIME")
	// A source failure after valid MP4 headers must never publish a partial object.
	header := binary.BigEndian.AppendUint32(nil, 24)
	header = append(header, "ftypisom\x00\x00\x00\x00isommp42"...)
	header = binary.BigEndian.AppendUint32(header, 1<<20)
	header = append(header, "mdat"...)
	header = append(header, make([]byte, 1024)...)
	_, err = store.Persist(t.Context(), task, artifact, io.MultiReader(bytes.NewReader(header), artifactBrokenReader{}))
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	assert.Empty(t, fake.objects)
}
