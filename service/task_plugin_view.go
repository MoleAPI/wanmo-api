package service

import (
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
)

// BuildTaskPluginView converts a persisted task into the deliberately narrow
// public shape permitted at JavaScript plugin boundaries.
func BuildTaskPluginView(task *model.Task) (dto.TaskView, error) {
	createdAt := task.CreatedAt
	if createdAt == 0 {
		createdAt = task.SubmitTime
	}
	view := dto.TaskView{
		TaskID:     task.TaskID,
		Platform:   string(task.Platform),
		Status:     string(task.Status),
		Progress:   task.Progress,
		FailReason: task.PublicFailReason(),
		CreatedAt:  createdAt,
		UpdatedAt:  task.UpdatedAt,
		FinishedAt: task.FinishTime,
	}
	if task.Status == model.TaskStatusFailure {
		view.FailReason = PublicTaskFailureMessage(task.FailReason)
	}
	if len(task.Data) > 0 {
		if err := common.Unmarshal(task.PublicData(), &view.Data); err != nil {
			if task.Status == model.TaskStatusFailure {
				view.Data = nil
				return view, nil
			}
			return dto.TaskView{}, err
		}
		publicFailure := ""
		if task.Status == model.TaskStatusFailure {
			publicFailure = view.FailReason
			if _, ok := view.Data.(string); ok {
				view.Data = publicFailure
			}
		} else if task.PrivateData.UpstreamTaskID == "" || task.PrivateData.UpstreamTaskID == task.TaskID {
			return view, nil
		}
		view.Data = publicTaskPluginData(view.Data, task.PrivateData.UpstreamTaskID, task.TaskID, publicFailure)
	}
	return view, nil
}

// publicTaskPluginData replaces private IDs and failure fields in a decoded snapshot.
func publicTaskPluginData(value any, privateTaskID, publicTaskID, publicFailure string) any {
	switch typed := value.(type) {
	case []any:
		for index, item := range typed {
			typed[index] = publicTaskPluginData(item, privateTaskID, publicTaskID, publicFailure)
		}
	case map[string]any:
		for key, item := range typed {
			if privateTaskID != "" && (key == "id" || key == "task_id" || key == "taskId") && item == privateTaskID {
				typed[key] = publicTaskID
				continue
			}
			if publicFailure != "" && item != nil {
				switch strings.ToLower(key) {
				case "error":
					if _, ok := item.(map[string]any); ok {
						typed[key] = map[string]any{"code": "task_failed", "message": publicFailure}
					} else {
						typed[key] = publicFailure
					}
					continue
				case "errors", "err", "message", "msg", "reason", "detail", "fail_reason", "failreason", "failure_reason",
					"error_message", "errormessage", "error_msg", "exception", "stack":
					typed[key] = publicFailure
					continue
				case "error_code", "errorcode":
					typed[key] = "task_failed"
					continue
				}
			}
			typed[key] = publicTaskPluginData(item, privateTaskID, publicTaskID, publicFailure)
		}
	}
	return value
}
