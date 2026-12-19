package controller

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	ginGzip "github.com/gin-contrib/gzip"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestV6PerModelLaneScale1200Groups(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping 1200-group scale measurement in short mode")
	}

	const (
		modelCount     = 200
		lanesPerModel  = 6
		totalGroups    = modelCount * lanesPerModel
	)

	db := modelManagementDB(t, "sqlite", "")
	require.NoError(t, db.AutoMigrate(&model.Log{}, &model.PerfMetric{}, &model.ModelStatusComponent{}, &model.SystemTask{}, &model.QuotaData{}))

	savedConfig := config.GlobalConfig.ExportAllConfigs()
	savedUsable := setting.UserUsableGroups2JSONString()
	savedAuto := setting.AutoGroups2JsonString()
	savedOfficial := ratio_setting.OfficialModelPricingJSON()
	savedModelRatio := ratio_setting.ModelRatio2JSONString()
	savedCompletionRatio := ratio_setting.CompletionRatio2JSONString()
	t.Cleanup(func() {
		require.NoError(t, config.GlobalConfig.LoadFromDB(savedConfig))
		require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(savedUsable))
		require.NoError(t, setting.UpdateAutoGroupsByJsonString(savedAuto))
		require.NoError(t, ratio_setting.UpdateOfficialModelPricing(savedOfficial))
		require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(savedModelRatio))
		require.NoError(t, ratio_setting.UpdateCompletionRatioByJSONString(savedCompletionRatio))
		model.InvalidatePricingCache()
	})

	laneRatios := []float64{0.25, 0.35, 0.50, 0.70, 0.85, 1.00}
	groupRatio := make(map[string]float64, totalGroups)
	usableGroups := make(map[string]string, totalGroups)
	autoGroups := make([]string, 0, totalGroups)
	modelRatios := make(map[string]float64, modelCount)
	completionRatios := make(map[string]float64, modelCount)
	officialPricing := make(map[string]map[string]any, modelCount/2)

	models := make([]*model.Model, 0, modelCount)
	channels := make([]*model.Channel, 0, totalGroups)
	abilities := make([]*model.Ability, 0, totalGroups)

	metaTemplate := `{"releaseTs":1764010580000,"contextWindow":200000,"maxInputTokens":128000,"maxOutputTokens":16384,"inputModalities":["text","image"],"outputModalities":["text"],"mode":"chat","series":"v6","categories":["chat","reasoning"],"isReasoning":true,"supportsTools":true,"supportsVision":true,"supportsCache":true,"supportedParametersAll":["temperature","top_p","max_tokens"]}`

	for mIdx := 0; mIdx < modelCount; mIdx++ {
		modelName := fmt.Sprintf("v6-model-%03d", mIdx)
		modelRatios[modelName] = 1.0 + float64(mIdx%10)*0.5
		completionRatios[modelName] = 3.0
		if mIdx%2 == 0 {
			inPrice := modelRatios[modelName] * 2.0
			officialPricing[modelName] = map[string]any{
				"input":             inPrice,
				"output":            inPrice * 3.0,
				"source_url":        "https://vendor.example.com/pricing",
				"source_checked_at": "2026-12-17T00:00:00Z",
			}
		}
		models = append(models, &model.Model{
			ModelName:   modelName,
			Description: fmt.Sprintf("Synthetic catalog description for %s supporting tool calling and structured outputs.", modelName),
			Tags:        "chat,reasoning",
			Metadata:    metaTemplate,
			Status:      1,
		})
		for lIdx := 0; lIdx < lanesPerModel; lIdx++ {
			g := fmt.Sprintf("s%02d-g1-%s", lIdx+1, modelName)
			groupRatio[g] = laneRatios[lIdx]
			usableGroups[g] = fmt.Sprintf("%s via s%02d-g1", modelName, lIdx+1)
			autoGroups = append(autoGroups, g)
			channels = append(channels, &model.Channel{
				Name:   fmt.Sprintf("ims-lane-%s-c01", g),
				Models: modelName,
				Group:  g,
				Status: common.ChannelStatusEnabled,
				Type:   constant.ChannelTypeOpenAI,
			})
		}
	}

	require.NoError(t, db.CreateInBatches(models, 100).Error)
	require.NoError(t, db.CreateInBatches(channels, 200).Error)
	for _, ch := range channels {
		abilities = append(abilities, &model.Ability{
			Group:     ch.Group,
			Model:     ch.Models,
			ChannelId: ch.Id,
			Enabled:   true,
		})
	}
	require.NoError(t, db.CreateInBatches(abilities, 200).Error)

	modelRatioBytes, _ := json.Marshal(modelRatios)
	completionRatioBytes, _ := json.Marshal(completionRatios)
	officialBytes, _ := json.Marshal(officialPricing)
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(string(modelRatioBytes)))
	require.NoError(t, ratio_setting.UpdateCompletionRatioByJSONString(string(completionRatioBytes)))
	require.NoError(t, ratio_setting.UpdateOfficialModelPricing(string(officialBytes)))

	groupRatioBytes, _ := json.Marshal(groupRatio)
	usableBytes, _ := json.Marshal(usableGroups)
	autoBytes, _ := json.Marshal(autoGroups)

	// Measure PUT /api/option/ atomic batch write (1,200 groups: GroupRatio + UserUsableGroups + AutoGroups).
	optEngine := atomicOptionRouter(true)
	putPayload, err := json.Marshal(map[string]any{
		"atomic": true,
		"options": []map[string]any{
			{"key": "GroupRatio", "value": string(groupRatioBytes)},
			{"key": "UserUsableGroups", "value": string(usableBytes)},
			{"key": "AutoGroups", "value": string(autoBytes)},
		},
	})
	require.NoError(t, err)

	runtime.GC()
	var mBefore, mAfter runtime.MemStats
	runtime.ReadMemStats(&mBefore)
	t0 := time.Now()
	putRec := atomicOptionRequest(optEngine, string(putPayload))
	putFirstDur := time.Since(t0)
	runtime.ReadMemStats(&mAfter)
	require.Equal(t, http.StatusOK, putRec.Code, putRec.Body.String())
	putFirstAlloc := mAfter.TotalAlloc - mBefore.TotalAlloc

	// Measure CAS update with expected values (simulating steady-state IMS sync write).
	groupRatio["s01-g1-v6-model-000"] = 0.26
	groupRatioBytes2, _ := json.Marshal(groupRatio)
	casPayload, err := json.Marshal(map[string]any{
		"atomic": true,
		"options": []map[string]any{
			{"key": "GroupRatio", "value": string(groupRatioBytes2), "expected": string(groupRatioBytes)},
			{"key": "UserUsableGroups", "value": string(usableBytes), "expected": string(usableBytes)},
			{"key": "AutoGroups", "value": string(autoBytes), "expected": string(autoBytes)},
		},
	})
	require.NoError(t, err)

	runtime.GC()
	runtime.ReadMemStats(&mBefore)
	t0 = time.Now()
	casRec := atomicOptionRequest(optEngine, string(casPayload))
	putCasDur := time.Since(t0)
	runtime.ReadMemStats(&mAfter)
	require.Equal(t, http.StatusOK, casRec.Code, casRec.Body.String())
	putCasAlloc := mAfter.TotalAlloc - mBefore.TotalAlloc

	t.Logf("[SCALE 1200] PUT /api/option/ (initial): payload=%d B (%.1f KB), latency=%s, total_alloc=%.2f MB",
		len(putPayload), float64(len(putPayload))/1024.0, putFirstDur, float64(putFirstAlloc)/(1024*1024))
	t.Logf("[SCALE 1200] PUT /api/option/ (CAS):     payload=%d B (%.1f KB), latency=%s, total_alloc=%.2f MB",
		len(casPayload), float64(len(casPayload))/1024.0, putCasDur, float64(putCasAlloc)/(1024*1024))

	model.InitChannelCache()

	gin.SetMode(gin.ReleaseMode)
	plainRouter := gin.New()
	plainRouter.GET("/api/pricing", fuegoNoBody(GetPricing))
	plainRouter.GET("/api/pricing/catalog", fuegoNoBody(GetPricingCatalog))

	gzipRouter := gin.New()
	gzipRouter.Use(ginGzip.Gzip(ginGzip.DefaultCompression))
	gzipRouter.GET("/api/pricing", fuegoNoBody(GetPricing))
	gzipRouter.GET("/api/pricing/catalog", fuegoNoBody(GetPricingCatalog))

	measureEndpoint := func(name, path string) {
		t.Helper()
		model.InvalidatePricingCache()
		// Force memory cache miss via invalidated pricing revision.
		runtime.GC()
		var s0, s1 runtime.MemStats
		runtime.ReadMemStats(&s0)
		start := time.Now()
		recCold := httptest.NewRecorder()
		plainRouter.ServeHTTP(recCold, httptest.NewRequest(http.MethodGet, path, nil))
		coldDur := time.Since(start)
		runtime.ReadMemStats(&s1)
		require.Equal(t, http.StatusOK, recCold.Code)
		rawLen := recCold.Body.Len()
		coldAlloc := s1.TotalAlloc - s0.TotalAlloc
		coldHeapPeak := int64(s1.HeapAlloc) - int64(s0.HeapAlloc)

		// Warm latency (cached, avg over 20 requests).
		const warmRuns = 20
		runtime.GC()
		runtime.ReadMemStats(&s0)
		start = time.Now()
		for i := 0; i < warmRuns; i++ {
			recWarm := httptest.NewRecorder()
			plainRouter.ServeHTTP(recWarm, httptest.NewRequest(http.MethodGet, path, nil))
			require.Equal(t, http.StatusOK, recWarm.Code)
		}
		warmAvg := time.Since(start) / warmRuns
		runtime.ReadMemStats(&s1)
		warmAlloc := (s1.TotalAlloc - s0.TotalAlloc) / warmRuns

		// Gzip size + warm gzip latency (avg over 20 runs).
		var recGz *httptest.ResponseRecorder
		start = time.Now()
		for i := 0; i < warmRuns; i++ {
			reqGz := httptest.NewRequest(http.MethodGet, path, nil)
			reqGz.Header.Set("Accept-Encoding", "gzip")
			recGz = httptest.NewRecorder()
			gzipRouter.ServeHTTP(recGz, reqGz)
			require.Equal(t, http.StatusOK, recGz.Code)
		}
		gzDur := time.Since(start) / warmRuns
		require.Equal(t, "gzip", recGz.Header().Get("Content-Encoding"))
		gzLen := recGz.Body.Len()

		// Sanity-verify gzip decompresses back to rawLen.
		gr, err := gzip.NewReader(bytes.NewReader(recGz.Body.Bytes()))
		require.NoError(t, err)
		decompressed, err := io.ReadAll(gr)
		require.NoError(t, err)
		require.NoError(t, gr.Close())
		assert.Equal(t, rawLen, len(decompressed))

		t.Logf("[SCALE 1200] GET %-30s raw=%7d B (%6.1f KB) | gzip=%6d B (%5.1f KB, %.1f%%) | cold=%8s (alloc=%5.2f MB, heap_delta=%+5.2f MB) | warm=%7s (alloc=%5.2f MB) | warm_gzip=%7s",
			name,
			rawLen, float64(rawLen)/1024.0,
			gzLen, float64(gzLen)/1024.0, float64(gzLen)*100.0/float64(rawLen),
			coldDur.Round(time.Microsecond), float64(coldAlloc)/(1024*1024), float64(coldHeapPeak)/(1024*1024),
			warmAvg.Round(time.Microsecond), float64(warmAlloc)/(1024*1024),
			gzDur.Round(time.Microsecond),
		)
	}

	measureEndpoint("/api/pricing", "/api/pricing")
	measureEndpoint("/api/pricing/catalog", "/api/pricing/catalog")
	measureEndpoint("/api/pricing/catalog?full=true", "/api/pricing/catalog?full=true")
}
