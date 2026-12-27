package agent

// 传话附图解析，对齐 MaiBot src/agent/images.py 的 resolve_images。
//
// 引用来源按 Python 优先级依次为：当前会话的聊天图片（SourceImages 索引）、
// 工作区 relay_images 下的 hash 文件。解析结果写入工作区
// relay_images，并以组件形式交给传话链路。

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/disintegration/imaging"
	_ "golang.org/x/image/bmp"
	_ "golang.org/x/image/webp"

	"MaiGo/internal/common/media"
)

const (
	// relayImageDir 工作区内放传话图片的子目录，对齐 Python 的 relay_images
	relayImageDir = "relay_images"
	// OutboundACPMaxImageBytes 压缩后出站单图原始字节上限（经 Base64 编码后约 2.67 MiB）
	OutboundACPMaxImageBytes = 2_100_000
	outboundJPEGMaxDimension = 65500
)

// relayHashPattern 工作区图片的 hash 形式，对齐 Python 的 [a-f0-9]{64}
var relayHashPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)

// RelayImage 一张已落盘的传话图片
type RelayImage struct {
	// Hash 图片内容哈希
	Hash string `json:"hash"`
	// Path 落盘路径
	Path string `json:"path"`
	// Content 供模型阅读的引用文本
	Content string `json:"content"`
}

// ImageResolver 提供解析传话图片所需的外部能力
type ImageResolver interface {
	// SourceImages 返回当前会话可用的图片来源索引
	SourceImages() map[string][]media.Ref
	// Workspace 返回 Agent 工作区目录
	Workspace() string
	// AllowAgentOnlyRefs 对齐 caller == agent_id：允许工作区 hash / 工作区路径
	AllowAgentOnlyRefs() bool
	// ResolveWorkspacePath 对齐 AgentService.image_path；未实现时返回空路径
	ResolveWorkspacePath(reference string) (string, error)
}

// FallbackImageResolver 可选能力：内存索引未命中时从持久化聊天历史回溯图片引用
type FallbackImageResolver interface {
	ResolveFallbackImage(ctx context.Context, reference string) ([]media.Ref, error)
}

// ResolveRelayImages 解析传话图片引用
//
// 对齐 Python resolve_images：引用必须是非空字符串列表；
// 空列表直接返回；每个引用先在会话图片索引里找，找不到再按
// 「持久化历史回溯」「工作区 hash 文件」「工作区路径」的顺序解析，都不匹配则报错。
func ResolveRelayImages(ctx context.Context, resolver ImageResolver, references []string) ([]RelayImage, error) {
	if resolver == nil {
		if len(references) == 0 {
			return nil, nil
		}
		return nil, fmt.Errorf("图片解析器未接线")
	}
	for _, reference := range references {
		if strings.TrimSpace(reference) == "" {
			return nil, fmt.Errorf("images 必须是非空图片引用组成的列表")
		}
	}
	if len(references) == 0 {
		return nil, nil
	}

	isOutbound := !resolver.AllowAgentOnlyRefs()
	available := resolver.SourceImages()
	workspace := strings.TrimSpace(resolver.Workspace())
	out := make([]RelayImage, 0, len(references))

	for _, reference := range references {
		ref := strings.TrimSpace(reference)

		if isOutbound {
			var matched []media.Ref
			if refs, ok := available[reference]; ok && len(refs) > 0 {
				matched = refs
			} else if refs, ok := available[ref]; ok && len(refs) > 0 {
				matched = refs
			}
			if len(matched) == 0 {
				if fb, ok := resolver.(FallbackImageResolver); ok {
					fallbackRefs, err := fb.ResolveFallbackImage(ctx, ref)
					if err != nil {
						return nil, err
					}
					matched = fallbackRefs
				}
			}
			if len(matched) == 0 {
				return nil, fmt.Errorf("当前聊天上下文中没有图片：%s；请使用带图消息 ID 或图片 hash", reference)
			}
			for _, item := range matched {
				data, err := readMediaRef(item)
				if err != nil {
					return nil, err
				}
				saved, err := saveRelayImage(workspace, data, item.Mime, true)
				if err != nil {
					return nil, err
				}
				out = append(out, saved)
			}
			continue
		}

		// Agent 自身可用工作区 hash 与工作区路径
		if relayHashPattern.MatchString(ref) {
			pattern := filepath.Join(workspace, relayImageDir, ref+".*")
			matches, err := filepath.Glob(pattern)
			if err != nil {
				return nil, err
			}
			if len(matches) != 1 {
				return nil, fmt.Errorf("没有唯一的工作区图片：%s", reference)
			}
			data, err := os.ReadFile(matches[0])
			if err != nil {
				return nil, err
			}
			saved, err := saveRelayImage(workspace, data, "", false)
			if err != nil {
				return nil, err
			}
			out = append(out, saved)
			continue
		}
		path, err := resolver.ResolveWorkspacePath(ref)
		if err != nil {
			return nil, err
		}
		if path != "" {
			data, err := os.ReadFile(path)
			if err != nil {
				return nil, err
			}
			saved, err := saveRelayImage(workspace, data, "", false)
			if err != nil {
				return nil, err
			}
			out = append(out, saved)
			continue
		}
		return nil, fmt.Errorf("当前聊天上下文中没有图片：%s；请使用带图消息 ID 或图片 hash", reference)
	}
	return out, nil
}

// readMediaRef 读取媒体引用指向的文件
func readMediaRef(ref media.Ref) ([]byte, error) {
	path := strings.TrimSpace(ref.Path)
	if path == "" {
		return nil, fmt.Errorf("图片引用缺少路径: hash=%s", ref.Hash)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取图片失败: %w", err)
	}
	return data, nil
}

// fitOutboundImageBytes 将超过单图大小上限的出站图片压缩至限额内，避免被外部 ACP Agent 拒收。
func fitOutboundImageBytes(data []byte, maxBytes int) ([]byte, error) {
	if len(data) <= maxBytes {
		return data, nil
	}
	decoded, err := imaging.Decode(bytes.NewReader(data), imaging.AutoOrientation(true))
	if err != nil {
		return nil, fmt.Errorf("传话附图解码失败: %w", err)
	}
	bounds := decoded.Bounds()
	baseW, baseH := bounds.Dx(), bounds.Dy()
	if baseW <= 0 || baseH <= 0 {
		return nil, fmt.Errorf("图片尺寸无效")
	}
	// 扁平化为白底 RGB，避免透明通道转 JPEG 后变黑
	rgb := image.NewRGBA(image.Rect(0, 0, baseW, baseH))
	draw.Draw(rgb, rgb.Bounds(), &image.Uniform{C: color.White}, image.Point{}, draw.Src)
	draw.Draw(rgb, rgb.Bounds(), decoded, bounds.Min, draw.Over)

	var img image.Image = rgb
	if maxDim := max(baseW, baseH); maxDim > outboundJPEGMaxDimension {
		ratio := float64(outboundJPEGMaxDimension) / float64(maxDim)
		baseW = max(1, int(float64(baseW)*ratio))
		baseH = max(1, int(float64(baseH)*ratio))
		img = imaging.Resize(img, baseW, baseH, imaging.Lanczos)
	}

	bestLen := len(data)
	scales := []float64{1.0, 0.85, 0.72, 0.6, 0.5, 0.4, 0.32, 0.25, 0.18, 0.12, 0.08, 0.05}
	qualities := []int{88, 82, 75, 68, 60, 50}
	for _, scale := range scales {
		candidateImg := img
		if scale < 1.0 {
			targetW := max(1, int(float64(baseW)*scale))
			targetH := max(1, int(float64(baseH)*scale))
			candidateImg = imaging.Resize(img, targetW, targetH, imaging.Lanczos)
		}
		for _, quality := range qualities {
			var buf bytes.Buffer
			if err := jpeg.Encode(&buf, candidateImg, &jpeg.Options{Quality: quality}); err != nil {
				continue
			}
			candidate := buf.Bytes()
			if len(candidate) < bestLen {
				bestLen = len(candidate)
			}
			if len(candidate) <= maxBytes {
				return candidate, nil
			}
		}
	}
	return nil, fmt.Errorf("图片压缩后仍超过单图大小上限（%d > %d 字节）", bestLen, maxBytes)
}

// saveRelayImage 把图片写入工作区 relay_images
//
// 对齐 Python save()：文件名用内容哈希，扩展名取 MIME 子类型，
// 出站超限图片自动压缩为 JPEG。
func saveRelayImage(workspace string, data []byte, mime string, outbound bool) (RelayImage, error) {
	if strings.TrimSpace(workspace) == "" {
		return RelayImage{}, fmt.Errorf("Agent 工作区未配置")
	}
	if len(data) == 0 {
		return RelayImage{}, fmt.Errorf("图片内容为空")
	}
	suffix, err := verifyImageFormat(data, mime)
	if err != nil {
		return RelayImage{}, err
	}
	if outbound && len(data) > OutboundACPMaxImageBytes {
		compressed, err := fitOutboundImageBytes(data, OutboundACPMaxImageBytes)
		if err != nil {
			return RelayImage{}, err
		}
		data = compressed
		suffix = "jpeg"
	}
	// 对齐 Python ImageComponent: sha256(binary_data).hexdigest()
	sum := sha256.Sum256(data)
	hash := hex.EncodeToString(sum[:])
	folder := filepath.Join(workspace, relayImageDir)
	if err := os.MkdirAll(folder, 0o755); err != nil {
		return RelayImage{}, fmt.Errorf("创建传话图片目录失败: %w", err)
	}
	path := filepath.Join(folder, hash+"."+suffix)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return RelayImage{}, fmt.Errorf("写入传话图片失败: %w", err)
	}
	return RelayImage{
		Hash:    hash,
		Path:    path,
		Content: fmt.Sprintf("[传话图片 hash=%s，附件文件=%s]", hash, path),
	}, nil
}

func verifyImageFormat(data []byte, mime string) (string, error) {
	_, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return "", fmt.Errorf("传话附图不是有效的图片文件: %w", err)
	}
	format = strings.ToLower(strings.TrimSpace(format))
	switch format {
	case "jpeg", "jpg":
		return "jpg", nil
	case "png", "gif", "webp", "bmp":
		return format, nil
	default:
		if sub := mimeSubtype(mime, data); sub != "" {
			return sub, nil
		}
		return "png", nil
	}
}

// ResolveAgentImagePath 对齐 AgentService.image_path：解析符号链接并校验路径落在 agentWorkspace 内
func ResolveAgentImagePath(reference, agentWorkspace string) (string, error) {
	reference = strings.TrimSpace(reference)
	if reference == "" {
		return "", fmt.Errorf("附图必须位于当前 Agent 工作目录。")
	}
	workspace := strings.TrimSpace(agentWorkspace)
	if workspace == "" {
		return "", fmt.Errorf("Agent 工作区未配置")
	}
	base, ok := canonicalPathForContainment(workspace, "")
	if !ok {
		return "", fmt.Errorf("Agent 工作区路径无效")
	}
	raw := filepath.FromSlash(strings.ReplaceAll(reference, "\\", "/"))
	target, ok := canonicalPathForContainment(raw, base)
	if !ok || !pathIsRelativeTo(target, base) {
		return "", fmt.Errorf("附图必须位于当前 Agent 工作目录。")
	}
	return target, nil
}

// mimeSubtype 从 MIME 取子类型作为扩展名，缺失时按内容嗅探
func mimeSubtype(mime string, data []byte) string {
	if parts := strings.SplitN(strings.TrimSpace(mime), "/", 2); len(parts) == 2 {
		sub := strings.ToLower(strings.TrimSpace(parts[1]))
		sub = strings.TrimPrefix(sub, "x-")
		if sub == "jpeg" {
			return "jpg"
		}
		if sub != "" && sub != "octet-stream" {
			return sub
		}
	}
	if len(data) >= 3 && data[0] == 0xFF && data[1] == 0xD8 {
		return "jpg"
	}
	if len(data) >= 4 && string(data[:4]) == "\x89PNG" {
		return "png"
	}
	if len(data) >= 6 && string(data[:3]) == "GIF" {
		return "gif"
	}
	return "png"
}
