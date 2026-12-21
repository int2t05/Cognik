package storage

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
)

// brokenUpload 模拟已经写出部分内容的输入随后失败。
type brokenUpload struct{}

func (brokenUpload) Read([]byte) (int, error) {
	return 0, errors.New("读取上传内容失败")
}

func TestLocalUploadPreservesFileOnReadFailure(t *testing.T) {
	ctx := context.Background()
	client, err := NewLocalStorageClient(t.TempDir(), "documents")
	if err != nil {
		t.Fatal(err)
	}
	const original = "已保存内容"
	if err := client.UploadFile(ctx, "documents", "draft", "article.md", strings.NewReader(original), int64(len(original)), "text/markdown"); err != nil {
		t.Fatal(err)
	}
	partial := io.MultiReader(strings.NewReader("新文件片段"), brokenUpload{})
	if err := client.UploadFile(ctx, "documents", "draft", "article.md", partial, 0, "text/markdown"); err == nil {
		t.Fatal("源文件读取失败应返回错误")
	}
	file, err := client.DownloadFile(ctx, "documents", "draft", "article.md")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	body, err := io.ReadAll(file)
	if err != nil || string(body) != original {
		t.Fatalf("旧内容应可完整读取，实际 %q，错误 %v", body, err)
	}
}
