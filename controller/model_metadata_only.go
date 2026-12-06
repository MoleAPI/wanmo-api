package controller

import (
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// UpdateModelMetadataOnly cannot fall through to the full model updater.
func UpdateModelMetadataOnly(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "Invalid metadata request", "code": "MODEL_METADATA_INVALID"})
		return
	}
	for _, char := range c.Param("id") {
		if char < '0' || char > '9' {
			c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "Invalid metadata request", "code": "MODEL_METADATA_INVALID"})
			return
		}
	}
	raw, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "Invalid metadata request", "code": "MODEL_METADATA_INVALID"})
		return
	}
	request, err := model.ParseModelMetadataOnly(raw)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "Invalid metadata request", "code": "MODEL_METADATA_INVALID"})
		return
	}
	result, err := model.UpdateModelMetadataOnly(id, request)
	writeModelMetadataResult(c, result, err)
}

func EnsureModelMetadata(c *gin.Context) {
	raw, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20))
	if err != nil {
		writeModelMetadataResult(c, model.ModelMetadataOnlyResult{}, model.ErrModelMetadataInvalid)
		return
	}
	request, err := model.ParseModelMetadataEnsure(raw)
	if err != nil {
		writeModelMetadataResult(c, model.ModelMetadataOnlyResult{}, err)
		return
	}
	result, err := model.EnsureModelMetadata(request)
	writeModelMetadataResult(c, result, err)
}

func writeModelMetadataResult(c *gin.Context, result model.ModelMetadataOnlyResult, err error) {
	if err == nil {
		c.JSON(http.StatusOK, gin.H{"success": true, "message": "", "data": result})
		return
	}
	status, code, message := http.StatusInternalServerError, "MODEL_METADATA_ERROR", "Metadata update failed"
	switch {
	case errors.Is(err, model.ErrModelMetadataInvalid):
		status, code, message = http.StatusBadRequest, "MODEL_METADATA_INVALID", "Invalid metadata request"
	case errors.Is(err, gorm.ErrRecordNotFound):
		status, code, message = http.StatusNotFound, "MODEL_METADATA_NOT_FOUND", "Model not found"
	case errors.Is(err, model.ErrModelMetadataConflict):
		status, code, message = http.StatusConflict, "MODEL_METADATA_CONFLICT", "Model metadata conflict"
	case errors.Is(err, model.ErrModelMetadataNotEligible):
		status, code, message = http.StatusConflict, "MODEL_METADATA_NOT_ELIGIBLE", "Model metadata is not eligible"
	}
	c.JSON(status, gin.H{"success": false, "message": message, "code": code})
}
