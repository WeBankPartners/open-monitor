package service

import (
	"fmt"
	"net/http"

	"github.com/WeBankPartners/open-monitor/monitor-server/middleware"
	"github.com/WeBankPartners/open-monitor/monitor-server/models"
	"github.com/WeBankPartners/open-monitor/monitor-server/services/db"
	"github.com/gin-gonic/gin"
)

func PluginKubernetesLog(c *gin.Context) {
	var request models.KubernetesLogPluginRequest
	if err := c.ShouldBindJSON(&request); err != nil || len(request.Inputs) == 0 {
		c.JSON(http.StatusOK, gin.H{"resultCode": "1", "resultMessage": "valid inputs are required"})
		return
	}
	action := c.Param("action")
	resultCode, resultMessage := "0", "success"
	outputs := make([]models.KubernetesLogPluginOutput, 0, len(request.Inputs))
	for _, input := range request.Inputs {
		var output models.KubernetesLogPluginOutput
		var err error
		switch action {
		case "upsert":
			output.ConfigGuid, err = db.UpsertKubernetesLogPolicy(input, middleware.GetOperateUser(c))
			output.Status = "saved"
		case "status":
			output, err = db.KubernetesLogPolicyStatus(input.ConfigGuid)
		case "disable":
			output.ConfigGuid = input.ConfigGuid
			err = db.DisableKubernetesLogPolicy(input.ConfigGuid)
			output.Status = "disabled"
		default:
			err = fmt.Errorf("unsupported Kubernetes log operation")
		}
		output.Guid, output.CallbackParameter = input.Guid, input.CallbackParameter
		output.ErrorCode = "0"
		if err != nil {
			output.Status = ""
			output.ErrorCode, output.ErrorMessage = "1", err.Error()
			resultCode, resultMessage = "1", err.Error()
		}
		outputs = append(outputs, output)
	}
	response := gin.H{"resultCode": resultCode, "resultMessage": resultMessage,
		"results": gin.H{"requestId": request.RequestID, "outputs": outputs}}
	c.JSON(http.StatusOK, response)
}
