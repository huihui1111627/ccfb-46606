package bitstore_test

import (
	"os"
	"testing"
)

// tempDirInstance 给同包的 Example 提供临时数据目录,
// 在普通测试里用 t.TempDir() 初始化(Example 拿不到 *testing.T)。
var tempDirInstance string

// setupTempDir 供同包 Example 取用已初始化的临时目录。
func setupTempDir() string { return tempDirInstance }

func TestSetupExampleDir(t *testing.T) {
	var err error
	tempDirInstance, err = os.MkdirTemp("", "bitstore-example-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tempDirInstance) })
}
