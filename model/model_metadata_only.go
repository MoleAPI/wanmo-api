package model

import (
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

var (
	ErrModelMetadataInvalid     = errors.New("invalid model metadata request")
	ErrModelMetadataConflict    = errors.New("model metadata conflict")
	ErrModelMetadataNotEligible = errors.New("model metadata is not eligible")
	errModelMetadataUnchanged   = errors.New("model metadata unchanged")
	contextDisplayTag           = regexp.MustCompile(`^([0-9]+)(?:\.([0-9]))?([KM])$`)
	descriptionURL              = regexp.MustCompile(`(?i)[a-z][a-z0-9+.-]*://|(?:mailto|data|javascript|file):|www\.|[\pL\pN-]+\.[a-z]{2,}\b`)
	descriptionMarkup           = regexp.MustCompile(`(?is)<(?:/?[a-z][^>]*|![^>]*|\?[^>]*)>`)
)

type ModelMetadataOnlyRequest struct {
	ModelName string `json:"model_name"`
	Expected  struct {
		Tags        string  `json:"tags"`
		Metadata    string  `json:"metadata"`
		Description *string `json:"description,omitempty"`
	} `json:"expected"`
	Description   *string                      `json:"description,omitempty"`
	AppendTags    []string                     `json:"append_tags"`
	MetadataPatch map[string]common.RawMessage `json:"metadata_patch"`
}

type ModelMetadataOnlyResult struct {
	ID          int     `json:"id"`
	ModelName   string  `json:"model_name"`
	Tags        string  `json:"tags"`
	Metadata    string  `json:"metadata"`
	Changed     bool    `json:"changed"`
	UpdatedTime int64   `json:"updated_time"`
	Description *string `json:"description,omitempty"`
}

// ParseModelMetadataOnly requires the complete narrow contract before any database access.
func ParseModelMetadataOnly(raw []byte) (ModelMetadataOnlyRequest, error) {
	var request ModelMetadataOnlyRequest
	fields, err := common.UnmarshalUniqueObject(raw)
	_, hasDescription := fields["description"]
	wantFields, wantExpected := 4, 2
	if hasDescription {
		wantFields++
		wantExpected++
	}
	if err != nil || len(fields) != wantFields {
		return request, ErrModelMetadataInvalid
	}
	for _, key := range []string{"model_name", "expected", "append_tags", "metadata_patch"} {
		if len(fields[key]) == 0 || string(fields[key]) == "null" {
			return request, ErrModelMetadataInvalid
		}
	}
	expected, err := common.UnmarshalUniqueObject(fields["expected"])
	if err != nil || len(expected) != wantExpected || common.GetJsonType(expected["tags"]) != "string" || common.GetJsonType(expected["metadata"]) != "string" || hasDescription && common.GetJsonType(expected["description"]) != "string" {
		return request, ErrModelMetadataInvalid
	}
	request, err = parseModelMetadataDisplay(fields)
	if err != nil {
		return request, err
	}
	if common.Unmarshal(fields["expected"], &request.Expected) != nil {
		return request, ErrModelMetadataInvalid
	}
	return request, nil
}

func parseModelMetadataDisplay(fields map[string]common.RawMessage) (ModelMetadataOnlyRequest, error) {
	var request ModelMetadataOnlyRequest
	if raw, exists := fields["description"]; exists {
		var description string
		if common.GetJsonType(raw) != "string" || common.Unmarshal(raw, &description) != nil || !validMetadataDescription(description) {
			return request, ErrModelMetadataInvalid
		}
		request.Description = &description
	}
	patch, err := common.UnmarshalUniqueObject(fields["metadata_patch"])
	if err != nil || len(patch) != 0 && len(patch) != 2 {
		return request, ErrModelMetadataInvalid
	}
	if len(patch) == 2 {
		var date string
		var ts int64
		if common.GetJsonType(patch["releaseDate"]) != "string" || common.Unmarshal(patch["releaseDate"], &date) != nil ||
			common.Unmarshal(patch["releaseTs"], &ts) != nil || ts <= 0 {
			return request, ErrModelMetadataInvalid
		}
		parsed, valid := metadataReleaseTime(date)
		if !valid || parsed.UnixMilli() != ts {
			return request, ErrModelMetadataInvalid
		}
	}
	if common.Unmarshal(fields["model_name"], &request.ModelName) != nil || common.Unmarshal(fields["append_tags"], &request.AppendTags) != nil || request.ModelName == "" || utf8.RuneCountInString(request.ModelName) > 128 || request.AppendTags == nil {
		return request, ErrModelMetadataInvalid
	}
	// A null array member would otherwise silently decode into an empty string.
	var tags []common.RawMessage
	if common.Unmarshal(fields["append_tags"], &tags) != nil {
		return request, ErrModelMetadataInvalid
	}
	for i, tag := range request.AppendTags {
		if common.GetJsonType(tags[i]) != "string" || !validMetadataTag(tag) {
			return request, ErrModelMetadataInvalid
		}
	}
	request.MetadataPatch = patch
	return request, nil
}

func validMetadataDescription(value string) bool {
	if !utf8.ValidString(value) || utf8.RuneCountInString(value) > 600 || descriptionMarkup.MatchString(value) || descriptionURL.MatchString(value) {
		return false
	}
	for _, char := range value {
		if unicode.IsControl(char) || unicode.Is(unicode.Cf, char) {
			return false
		}
	}
	return true
}

func metadataReleaseTime(date string) (time.Time, bool) {
	layout := time.RFC3339Nano
	if len(date) == 10 {
		layout = time.DateOnly
	}
	parsed, err := time.Parse(layout, date)
	canonical := parsed.Format(layout) == date || layout != time.DateOnly && parsed.UTC().Format("2006-01-02T15:04:05.000Z") == date
	valid := err == nil && canonical && (layout == time.DateOnly || strings.HasSuffix(date, "Z")) &&
		parsed.Year() >= 2000 && parsed.Year() < 2100 && parsed.Nanosecond()%int(time.Millisecond) == 0
	return parsed, valid
}

func validMetadataTag(tag string) bool {
	if slices.Contains([]string{"Text", "Image", "Audio", "Video", "Reasoning", "Tools", "ParallelTools", "Files", "Vision", "Cache", "StructuredOutput", "WebSearch", "ComputerUse", "CodeExecution", "FileSearch", "Streaming", "AudioInput", "AudioOutput", "VideoInput", "VideoOutput"}, tag) {
		return true
	}
	parts := contextDisplayTag.FindStringSubmatch(tag)
	if parts == nil {
		return false
	}
	whole, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || whole > 10000 {
		return false
	}
	tenths := whole * 10
	if parts[2] != "" {
		tenths += int64(parts[2][0] - '0')
	}
	if parts[3] == "M" {
		tenths *= 1000
	}
	return tenths > 0 && tenths <= 100000
}

// UpdateModelMetadataOnly locks only the target row; it never creates option anchors.
func UpdateModelMetadataOnly(id int, request ModelMetadataOnlyRequest) (ModelMetadataOnlyResult, error) {
	metadataMutationMu.Lock()
	defer metadataMutationMu.Unlock()
	var result ModelMetadataOnlyResult
	// Do not put original metadata or conflicting values in SQL error logs.
	err := DB.Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)}).Transaction(func(tx *gorm.DB) error {
		if common.UsingMainDatabase(common.DatabaseTypeSQLite) {
			// SQLite needs its writer lock before reading the CAS snapshot.
			if err := tx.Model(&Model{}).Where("id = ?", id).UpdateColumn("updated_time", gorm.Expr("updated_time")).Error; err != nil {
				return err
			}
		}
		var row Model
		if err := lockForUpdate(tx).First(&row, id).Error; err != nil {
			return err
		}
		if row.NameRule != NameRuleExact || row.SyncOfficial != 1 {
			return ErrModelMetadataNotEligible
		}
		if row.ModelName != request.ModelName || row.Tags != request.Expected.Tags || row.Metadata != request.Expected.Metadata {
			return ErrModelMetadataConflict
		}
		var err error
		result, err = applyModelMetadataDisplay(row, request)
		if err != nil {
			return err
		}
		if !result.Changed {
			return errModelMetadataUnchanged
		}
		result.UpdatedTime = common.GetTimestamp()
		changes := map[string]any{"tags": result.Tags, "metadata": result.Metadata, "updated_time": result.UpdatedTime}
		if result.Description != nil {
			changes["description"] = *result.Description
		}
		if err := tx.Model(&row).Updates(changes).Error; err != nil {
			return err
		}
		return bumpSyncTopic(tx, SyncTopicModels)
	})
	if errors.Is(err, errModelMetadataUnchanged) {
		return result, nil
	}
	if err == nil {
		InvalidatePricingCache()
		RefreshPricing()
	}
	return result, err
}

// applyModelMetadataDisplay preserves opaque values while changing only display fields.
func applyModelMetadataDisplay(row Model, request ModelMetadataOnlyRequest) (ModelMetadataOnlyResult, error) {
	var result ModelMetadataOnlyResult
	if request.Description != nil {
		if request.Expected.Description == nil || row.Description != *request.Expected.Description || row.Description != "" && row.Description != *request.Description {
			return result, ErrModelMetadataConflict
		}
		result.Description = request.Description
	}
	metadata := map[string]common.RawMessage{}
	if row.Metadata != "" {
		var err error
		metadata, err = common.UnmarshalUniqueObject([]byte(row.Metadata))
		if err != nil {
			return result, ErrModelMetadataInvalid
		}
	}
	falseFields := map[string][]string{
		"Text": {"supportsText"}, "Image": {"supportsImageGeneration"}, "Reasoning": {"isReasoning"},
		"Tools": {"supportsTools"}, "ParallelTools": {"supportsTools", "supportsParallelTools"},
		"Files": {"supportsFiles", "supportsPdf"}, "Vision": {"supportsVision"}, "Cache": {"supportsCache"},
		"StructuredOutput": {"supportsResponseFormat", "supportsNativeStructuredOutput"},
		"WebSearch":        {"supportsWebSearch"}, "ComputerUse": {"supportsComputerUse"},
		"CodeExecution": {"supportsCodeExecution"}, "FileSearch": {"supportsFileSearch"},
		"Streaming": {"supportsStreaming", "supportsNativeStreaming"},
		"Audio":     {"supportsAudio"}, "AudioInput": {"supportsAudio", "supportsAudioInput"}, "AudioOutput": {"supportsAudioOutput"},
		"Video": {"supportsVideo"}, "VideoInput": {"supportsVideo", "supportsVideoInput"}, "VideoOutput": {"supportsVideoOutput"},
	}
	tags := row.Tags
	seen := map[string]bool{}
	for tag := range strings.SplitSeq(tags, ",") {
		seen[strings.TrimSpace(tag)] = true
	}
	for _, tag := range request.AppendTags {
		for _, field := range falseFields[tag] {
			if strings.TrimSpace(string(metadata[field])) == "false" {
				return result, ErrModelMetadataConflict
			}
		}
		if !seen[tag] {
			if tags != "" && !strings.HasSuffix(tags, ",") {
				tags += ","
			}
			tags += tag
			seen[tag] = true
		}
	}
	if utf8.RuneCountInString(tags) > 255 {
		return result, ErrModelMetadataInvalid
	}
	metadataChanged := false
	for key, proposed := range request.MetadataPatch {
		existing, found := metadata[key]
		if found && string(existing) != "null" && string(existing) != `""` {
			if key == "releaseDate" {
				var oldDate, newDate string
				if common.Unmarshal(existing, &oldDate) != nil || common.Unmarshal(proposed, &newDate) != nil {
					return result, ErrModelMetadataConflict
				}
				oldTime, oldValid := metadataReleaseTime(oldDate)
				newTime, _ := metadataReleaseTime(newDate)
				if !oldValid || !oldTime.Equal(newTime) {
					return result, ErrModelMetadataConflict
				}
			} else {
				var oldTS, newTS int64
				if common.Unmarshal(existing, &oldTS) != nil || common.Unmarshal(proposed, &newTS) != nil || oldTS != newTS {
					return result, ErrModelMetadataConflict
				}
			}
			continue
		}
		metadata[key] = proposed
		metadataChanged = true
	}
	result = ModelMetadataOnlyResult{ID: row.Id, ModelName: row.ModelName, Tags: tags, Metadata: row.Metadata, UpdatedTime: row.UpdatedTime, Description: result.Description}
	if metadataChanged {
		encoded, err := common.Marshal(metadata)
		if err != nil {
			return result, err
		}
		result.Metadata = string(encoded)
	}
	result.Changed = tags != row.Tags || metadataChanged || result.Description != nil && *result.Description != row.Description
	return result, nil
}
