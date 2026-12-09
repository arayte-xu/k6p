// Package secrets 负责把场景里的 secretRef 解析成真正的密钥值。
//
// 设计上的两条线：
//
//  1. 密钥不落 spec、不落库、不进日志。spec 里只有 secretRef（一个名字），
//     值来自控制面的环境变量或一个 JSON 文件；
//  2. 解析不出来就**立刻失败**，绝不带着空密钥继续跑。
//     空密钥算出来的 HMAC 是错的，服务端会回一片 401——报告上看起来是「服务不稳定」，
//     实际是「密钥没配」，这种误判比直接报错贵得多。
package secrets

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/arayte-xu/k6p/pkg/model"
)

// FileEnv 指向一个 JSON 文件，内容形如 {"shop-hmac": "s3cret"}。
const FileEnv = "K6P_SECRETS_FILE"

// EnvName 把 secretRef 映射成环境变量名：
// shop.hmac-prod → K6P_SECRET_SHOP_HMAC_PROD。
func EnvName(ref string) string {
	var b strings.Builder
	b.WriteString("K6P_SECRET_")
	for _, r := range strings.ToUpper(ref) {
		switch {
		case r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

// Resolve 解析一个 secretRef。找不到时返回的 error 会告诉人去哪儿配。
func Resolve(ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", fmt.Errorf("secretRef 为空")
	}
	// env:FOO 是「直接用某个环境变量」的写法，方便接已有的注入链路（K8s Secret 等）。
	if name, ok := strings.CutPrefix(ref, "env:"); ok {
		if v := os.Getenv(name); v != "" {
			return v, nil
		}
		return "", fmt.Errorf("环境变量 %s 没有值（secretRef=%s）", name, ref)
	}
	if v := os.Getenv(EnvName(ref)); v != "" {
		return v, nil
	}
	if path := os.Getenv(FileEnv); path != "" {
		if v, err := fromFile(path, ref); err != nil {
			return "", err
		} else if v != "" {
			return v, nil
		}
	}
	return "", fmt.Errorf("找不到密钥 %q：设置环境变量 %s，或用 %s 指向一个 {\"%s\": \"...\"} 的 JSON 文件",
		ref, EnvName(ref), FileEnv, ref)
}

// fromFile 从 JSON 文件里读一个 key。文件本身有问题时报错，缺这个 key 时返回空串，
// 让调用方继续尝试其它来源并给出统一的提示。
func fromFile(path, ref string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("读取 %s 指向的密钥文件失败：%w", FileEnv, err)
	}
	var m map[string]string
	if err := json.Unmarshal(b, &m); err != nil {
		return "", fmt.Errorf("%s 指向的文件不是 {\"name\": \"value\"} 形式的 JSON：%w", FileEnv, err)
	}
	return m[ref], nil
}

// SignerEnv 返回跑这次场景需要额外注入给 k6 的环境变量。
//
// 没有签名配置、或用的算法不需要密钥（md5-concat）时返回 nil。
func SignerEnv(spec *model.Spec) (map[string]string, error) {
	if spec == nil || spec.Signer == nil {
		return nil, nil
	}
	if spec.Signer.Algo == "md5-concat" {
		return nil, nil
	}
	v, err := Resolve(spec.Signer.SecretRef)
	if err != nil {
		return nil, fmt.Errorf("签名密钥不可用：%w", err)
	}
	return map[string]string{"SIGN_SECRET": v}, nil
}

// Merge 合并两组环境变量，后写入的覆盖先写入的。
func Merge(base, extra map[string]string) map[string]string {
	if len(extra) == 0 {
		return base
	}
	out := make(map[string]string, len(base)+len(extra))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range extra {
		out[k] = v
	}
	return out
}
