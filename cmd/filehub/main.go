// filehub 是文件中转服务的命令行客户端，支持上传、查询、下载。
//
// 编译（在仓库根目录）：
//
//	go build -o filehub ./cmd/filehub
//
// 用法：
//
//	filehub upload ./build.log
//	filehub list
//	filehub list zip
//	filehub download -o ./downloads build.log
//
// 服务地址、用户名、口令都可以用 -server / -user / -token 覆盖，
// 也可以用环境变量 FILEHUB_SERVER / FILEHUB_USER / FILEHUB_TOKEN 覆盖。
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	defaultServer = "http://81.70.210.89:8080"
	defaultUser   = "houle"
	defaultToken  = "6e2e2e217598e31fa3be96462c49b8abe7440f503bffb25b"
)

// client 持有服务端连接信息
type client struct {
	base  string
	user  string
	token string
	http  *http.Client
}

// fileInfo 对应服务端返回的文件信息
type fileInfo struct {
	Name         string `json:"name"`
	Size         int64  `json:"size"`
	ModifiedTime string `json:"modified_time"`
}

// apiResponse 服务端通用响应
type apiResponse struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

func main() {
	fs := flag.NewFlagSet("filehub", flag.ExitOnError)
	server := fs.String("server", envOr("FILEHUB_SERVER", defaultServer), "服务地址")
	user := fs.String("user", envOr("FILEHUB_USER", defaultUser), "用户名")
	token := fs.String("token", envOr("FILEHUB_TOKEN", defaultToken), "访问口令")
	fs.Usage = func() { usage(fs) }
	fs.Parse(os.Args[1:])

	args := fs.Args()
	if len(args) == 0 {
		usage(fs)
		os.Exit(2)
	}

	c := &client{
		base:  strings.TrimRight(*server, "/"),
		user:  *user,
		token: *token,
		http:  &http.Client{}, // 不设总超时，避免大文件被截断
	}

	var err error
	switch args[0] {
	case "upload", "up":
		if len(args) < 2 {
			err = errors.New("请指定要上传的文件")
			break
		}
		err = c.uploadAll(args[1:])
	case "list", "ls":
		err = c.list(strings.Join(args[1:], " "))
	case "download", "get":
		err = c.downloadCmd(args[1:])
	default:
		fmt.Fprintf(os.Stderr, "未知命令: %s\n\n", args[0])
		usage(fs)
		os.Exit(2)
	}

	if err != nil {
		fmt.Fprintf(os.Stderr, "错误: %v\n", err)
		os.Exit(1)
	}
}

func usage(fs *flag.FlagSet) {
	fmt.Fprintf(os.Stderr, `文件中转 CLI

用法:
  filehub upload <文件> [文件...]
  filehub list [关键字]
  filehub download [-o 目录] <文件名> [文件名...]

全局参数（写在子命令之前）:
`)
	fs.PrintDefaults()
	fmt.Fprintf(os.Stderr, `
示例:
  filehub upload ./build.log
  filehub list
  filehub list log
  filehub download -o ./downloads build.log
  filehub -server http://127.0.0.1:8080 list
`)
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// uploadAll 逐个上传文件，全部尝试完毕后再汇总错误
func (c *client) uploadAll(paths []string) error {
	var failed int
	for _, path := range paths {
		if err := c.upload(path); err != nil {
			fmt.Fprintf(os.Stderr, "上传失败 %s: %v\n", path, err)
			failed++
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d 个文件上传失败", failed)
	}
	return nil
}

// upload 流式上传单个文件，不把整个文件读进内存
func (c *client) upload(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return err
	}
	if info.IsDir() {
		return errors.New("不支持目录，请指定文件")
	}

	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	go func() {
		part, err := mw.CreateFormFile("file", filepath.Base(path))
		if err != nil {
			pw.CloseWithError(err)
			return
		}
		if _, err := io.Copy(part, f); err != nil {
			pw.CloseWithError(err)
			return
		}
		if err := mw.Close(); err != nil {
			pw.CloseWithError(err)
			return
		}
		pw.Close()
	}()

	u := c.base + "/upload?" + url.Values{"username": {c.user}}.Encode()
	req, err := http.NewRequest(http.MethodPost, u, pr)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("X-Token", c.token)

	fmt.Printf("上传 %s (%s) ...\n", filepath.Base(path), humanSize(info.Size()))

	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return readError(resp)
	}

	var api apiResponse
	if err := json.NewDecoder(resp.Body).Decode(&api); err != nil {
		return fmt.Errorf("解析响应失败: %w", err)
	}
	var data struct {
		Name        string `json:"name"`
		Size        int64  `json:"size"`
		Overwritten bool   `json:"overwritten"`
	}
	json.Unmarshal(api.Data, &data)

	suffix := ""
	if data.Overwritten {
		suffix = "（覆盖了同名文件）"
	}
	fmt.Printf("完成: %s，%s%s\n", data.Name, humanSize(data.Size), suffix)
	return nil
}

// list 列出当前用户的文件
func (c *client) list(keyword string) error {
	q := url.Values{"username": {c.user}}
	if keyword != "" {
		q.Set("keyword", keyword)
	}

	resp, err := c.get("/query", q)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return readError(resp)
	}

	var api apiResponse
	if err := json.NewDecoder(resp.Body).Decode(&api); err != nil {
		return fmt.Errorf("解析响应失败: %w", err)
	}
	var data struct {
		Username string     `json:"username"`
		Files    []fileInfo `json:"files"`
		Count    int        `json:"count"`
	}
	if err := json.Unmarshal(api.Data, &data); err != nil {
		return fmt.Errorf("解析文件列表失败: %w", err)
	}

	if data.Count == 0 {
		if keyword != "" {
			fmt.Printf("用户 %s 下没有匹配 %q 的文件\n", data.Username, keyword)
		} else {
			fmt.Printf("用户 %s 下还没有文件\n", data.Username)
		}
		return nil
	}

	const nameCol = 42
	fmt.Printf("%s  %s  %s\n", padRight("名称", nameCol), padLeft("大小", 10), "修改时间")
	for _, f := range data.Files {
		fmt.Printf("%s  %s  %s\n",
			padRight(truncateDisplay(f.Name, nameCol), nameCol),
			padLeft(humanSize(f.Size), 10),
			formatTime(f.ModifiedTime))
	}
	fmt.Printf("\n用户 %s，共 %d 个文件\n", data.Username, data.Count)
	return nil
}

// downloadCmd 解析下载参数
func (c *client) downloadCmd(args []string) error {
	fs := flag.NewFlagSet("download", flag.ExitOnError)
	outDir := fs.String("o", ".", "保存目录")
	fs.Parse(args)

	names := fs.Args()
	if len(names) == 0 {
		return errors.New("请指定要下载的文件名，可先用 list 查看")
	}

	var failed int
	for _, name := range names {
		if err := c.download(name, *outDir); err != nil {
			fmt.Fprintf(os.Stderr, "下载失败 %s: %v\n", name, err)
			failed++
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d 个文件下载失败", failed)
	}
	return nil
}

// download 下载单个文件到本地目录
func (c *client) download(name, outDir string) error {
	if err := os.MkdirAll(outDir, 0755); err != nil {
		return fmt.Errorf("创建目录失败: %w", err)
	}

	q := url.Values{"username": {c.user}, "filename": {name}}
	resp, err := c.get("/download", q)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return readError(resp)
	}

	target := filepath.Join(outDir, filepath.Base(name))
	f, err := os.Create(target)
	if err != nil {
		return fmt.Errorf("创建本地文件失败: %w", err)
	}

	size, copyErr := io.Copy(f, resp.Body)
	closeErr := f.Close()
	if copyErr != nil {
		os.Remove(target)
		return fmt.Errorf("写入失败: %w", copyErr)
	}
	if closeErr != nil {
		os.Remove(target)
		return fmt.Errorf("写入失败: %w", closeErr)
	}

	fmt.Printf("已下载: %s -> %s (%s)\n", name, target, humanSize(size))
	return nil
}

func (c *client) get(path string, q url.Values) (*http.Response, error) {
	u := c.base + path + "?" + q.Encode()
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Token", c.token)
	return c.http.Do(req)
}

// readError 把服务端的 JSON 错误转成可读信息
func readError(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var api apiResponse
	if err := json.Unmarshal(body, &api); err == nil && api.Message != "" {
		return fmt.Errorf("%s (HTTP %d)", api.Message, resp.StatusCode)
	}
	text := strings.TrimSpace(string(body))
	if text == "" {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return fmt.Errorf("HTTP %d: %s", resp.StatusCode, text)
}

func humanSize(n int64) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%d B", n)
	case n < 1024*1024:
		return fmt.Sprintf("%.1f KB", float64(n)/1024)
	case n < 1024*1024*1024:
		return fmt.Sprintf("%.1f MB", float64(n)/(1024*1024))
	default:
		return fmt.Sprintf("%.2f GB", float64(n)/(1024*1024*1024))
	}
}

func formatTime(s string) string {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return s
	}
	return t.Local().Format("2006-01-02 15:04:05")
}

// displayWidth 粗略计算终端显示宽度，全角字符按 2 列
func displayWidth(s string) int {
	width := 0
	for _, r := range s {
		width += runeWidth(r)
	}
	return width
}

func runeWidth(r rune) int {
	switch {
	case r >= 0x1100 && r <= 0x115f,
		r >= 0x2e80 && r <= 0xa4cf,
		r >= 0xac00 && r <= 0xd7a3,
		r >= 0xf900 && r <= 0xfaff,
		r >= 0xfe30 && r <= 0xfe6f,
		r >= 0xff00 && r <= 0xff60,
		r >= 0xffe0 && r <= 0xffe6:
		return 2
	default:
		return 1
	}
}

func padRight(s string, width int) string {
	if gap := width - displayWidth(s); gap > 0 {
		return s + strings.Repeat(" ", gap)
	}
	return s
}

func padLeft(s string, width int) string {
	if gap := width - displayWidth(s); gap > 0 {
		return strings.Repeat(" ", gap) + s
	}
	return s
}

// truncateDisplay 超长文件名按显示宽度截断
func truncateDisplay(s string, max int) string {
	if displayWidth(s) <= max {
		return s
	}
	var b strings.Builder
	width := 0
	for _, r := range s {
		rw := runeWidth(r)
		if width+rw > max-3 {
			break
		}
		b.WriteRune(r)
		width += rw
	}
	return b.String() + "..."
}
