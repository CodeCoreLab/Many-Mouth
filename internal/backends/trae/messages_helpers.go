package trae

import (
	"strings"

	"github.com/many-mouth/many-mouth/internal/core/model"
)

// messagesHaveImages 判断消息列表里是否包含图片片段。
func messagesHaveImages(messages []model.Message) bool {
	for _, msg := range messages {
		for _, part := range msg.Content {
			switch strings.ToLower(part.Type) {
			case "image_url", "image", "input_image":
				return true
			}
		}
	}
	return false
}
