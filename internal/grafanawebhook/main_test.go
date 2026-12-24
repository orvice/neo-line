package grafanawebhook

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"
)

// TestMain 读取 TEST_MONGO_URI 供各 MongoDB 用例共享。
//
// 使用 TestMain 而不是在每个用例里读环境变量，是为了让“未配置”只在一处
// 判定，避免不同用例对门控语义产生分歧。
func TestMain(m *testing.M) {
	mongoTestURI = os.Getenv("TEST_MONGO_URI")
	os.Exit(m.Run())
}

// marshalPayload 把 Payload 序列化回 Grafana 形状的 JSON。
//
// 处理器测试需要“原始字节”，而 testdata 的加载路径返回的是已解析结构，
// 因此这里重新序列化。字段顺序不影响任何断言（处理器只做语义解析）。
func marshalPayload(payload Payload) ([]byte, error) {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(payload); err != nil {
		return nil, err
	}
	return bytes.TrimSpace(buf.Bytes()), nil
}
