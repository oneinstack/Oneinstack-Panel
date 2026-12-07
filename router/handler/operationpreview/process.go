package operationpreview

import (
	"bytes"
	"encoding/json"
	"github.com/gin-gonic/gin"
	"io"
	"oneinstack/core"
)

// Legacy discoverable endpoint creates the same single-use preview. It never
// bypasses confirmation or directly signals a process.
func PreviewProcessTermination(c *gin.Context) {
	body, err := io.ReadAll(io.LimitReader(c.Request.Body, 16<<10))
	if err != nil {
		core.HandleError(c, core.NewError(core.ErrBadRequest, "进程参数无效"))
		return
	}
	if !json.Valid(body) {
		core.HandleError(c, core.NewError(core.ErrBadRequest, "需要 pid、createTime，可选 tree、force"))
		return
	}
	envelope, _ := json.Marshal(struct {
		Operation string          `json:"operation"`
		Payload   json.RawMessage `json:"payload"`
	}{"process.terminate", body})
	c.Request.Body = io.NopCloser(bytes.NewReader(envelope))
	c.Request.ContentLength = int64(len(envelope))
	Preview(c)
}
