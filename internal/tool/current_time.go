package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

func CurrentTime() Definition {
	return Definition{
		Name:        "current_time",
		Description: "Get the current time in RFC3339 or RFC1123 format. Use timezone for IANA zones such as Asia/Shanghai; defaults to UTC.",
		InputSchema: json.RawMessage(`{
			"type":"object",
			"properties":{
				"format":{
					"type":"string",
					"enum":["RFC3339","RFC1123"],
					"description":"Output timestamp format; defaults to RFC3339."
				},
				"timezone":{
					"type":"string",
					"description":"IANA timezone name, for example Asia/Shanghai or America/Los_Angeles; defaults to UTC."
				}
			},
			"required":[],
			"additionalProperties":false
		}`),
		Handler: func(_ context.Context, input json.RawMessage) (json.RawMessage, error) {
			var request struct {
				Format   string `json:"format"`
				Timezone string `json:"timezone"`
			}
			if err := json.Unmarshal(input, &request); err != nil {
				return nil, err
			}
			layout := time.RFC3339
			if request.Format == "RFC1123" {
				layout = time.RFC1123
			}
			location := time.UTC
			timezone := strings.TrimSpace(request.Timezone)
			if timezone != "" && !strings.EqualFold(timezone, "UTC") {
				loaded, err := time.LoadLocation(timezone)
				if err != nil {
					return nil, fmt.Errorf("load timezone %q: %w", timezone, err)
				}
				location = loaded
			}
			return json.Marshal(map[string]string{
				"format":   layout,
				"time":     time.Now().In(location).Format(layout),
				"timezone": location.String(),
			})
		},
	}
}
