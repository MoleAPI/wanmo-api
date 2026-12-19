package common

import (
	"bytes"
	"fmt"
	"io"
	"regexp"
	"strconv"

	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/common"
)

var samplingModelPattern = regexp.MustCompile(`(?i)(?:^|[/.:])(?:claude(?:[-.@:/]|$)|gpt-([0-9]+)(?:[-.@:/]|$))`)

// FilterModelSamplingBody removes legacy parameters after overrides, including
// on passthrough requests. The caller still owns the original body storage.
func FilterModelSamplingBody(body io.Reader, info *RelayInfo) (io.Reader, io.Closer, error) {
	unchanged := io.NopCloser(body)
	if body == nil || info == nil {
		return body, unchanged, nil
	}
	dropSampling, dropStop := false, false
	models := [2]string{info.OriginModelName, ""}
	if info.ChannelMeta != nil {
		models[1] = info.UpstreamModelName
	}
	for _, model := range models {
		match := samplingModelPattern.FindStringSubmatch(model)
		if match == nil {
			continue
		}
		if match[1] == "" {
			dropSampling = true
			continue
		}
		if major, err := strconv.Atoi(match[1]); err == nil && major >= 5 {
			dropSampling, dropStop = true, true
		}
	}
	if !dropSampling {
		return body, unchanged, nil
	}
	source := body
	replayable, ok := body.(common.ReplayableBody)
	if ok {
		reader, err := replayable.NewReader()
		if err != nil {
			return nil, nil, err
		}
		defer reader.Close()
		source = reader
	}
	data, err := io.ReadAll(source)
	if err != nil {
		return nil, nil, err
	}
	if len(data) == 0 {
		return bytes.NewReader(data), unchanged, nil
	}
	if !ojson.ValidBytes(data) || !ojson.GetBytesNoCopy(data, "@this").IsObject() {
		return nil, nil, fmt.Errorf("filter model sampling parameters: expected a JSON object")
	}
	doc := ojson.NewDoc(data)
	for _, key := range []string{"temperature", "top_p", "top_k", "frequency_penalty", "presence_penalty", "repetition_penalty", "seed", "logit_bias", "logprobs", "top_logprobs"} {
		if err := DeleteJSONMember(doc, key); err != nil {
			return nil, nil, err
		}
	}
	if dropStop {
		if err := DeleteJSONMember(doc, "stop"); err != nil {
			return nil, nil, err
		}
	}
	if doc.Len() == len(data) {
		if ok {
			return body, unchanged, nil
		}
		return bytes.NewReader(data), unchanged, nil
	}
	return NewOutboundJSONBody(doc.Bytes())
}

// NewOutboundJSONBody wraps the already-marshaled upstream request body into a
// BodyStorage. When disk cache is enabled and the payload exceeds the configured
// threshold, the data is written to a temp file and the original []byte can be
// GC'd, significantly reducing the heap residency while waiting for the
// upstream provider to respond (the dominant cost for large base64 payloads).
//
// In memory mode the underlying memoryStorage reuses the same backing array,
// so this is equivalent to bytes.NewReader(data) in terms of memory usage.
//
// The caller MUST invoke closer.Close() once the upstream call has finished
// (typically via defer) to release the disk file / memory accounting.
//
// The returned body reads through its own cursor and exposes its size and
// replay capability. Request construction uses that metadata to populate
// ContentLength and GetBody. Closing the body, as the transport does, releases
// only its cursor; the caller retains ownership of the underlying storage
// through the separately returned closer.
func NewOutboundJSONBody(data []byte) (body common.ReplayableBody, closer io.Closer, err error) {
	storage, err := common.CreateBodyStorage(data)
	if err != nil {
		return nil, nil, err
	}
	return common.NewReplayableBodyReader(storage), storage, nil
}
