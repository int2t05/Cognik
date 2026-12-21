// 识别不宜交给公开搜索服务的查询及凭据特征。
package textutil

import (
	"net/netip"
	"regexp"
	"strings"
)

// 明确的范围限制与组织归属随整轮请求生效，避免工具改写时丢失。
var localScope = regexp.MustCompile(`(?i)不(?:要|允许|可|得|用)?(?:联网|上网|外搜|外发|搜索网络)|禁止(?:联网|外发)|(?:仅|只)(?:使用|查阅|查询|检索|查|搜|根据|依据|在|从)[^，,。！？?!；;\n]{0,64}(?:知识库|库内|内部资料|本地文档)|仅查库|只查库|我们(?:的)?(?:公司|部门|团队|单位|项目组)|本(?:公司|部门|单位|团队)|我司|公司内部|内部(?:流程|制度|文档|资料|配置|工单|公告|通讯录)|内网(?:地址|系统|服务|配置|文档)|\b(?:our (?:company|team|department)|internal only|no web search|do not (?:browse|search the web))\b`)

// 覆盖口语禁令和英文限制，不能仅凭出现“联网”或“知识库”就禁止公开检索。
var noExternalSearch = regexp.MustCompile(
	`(?i)(?:别|勿|禁止|不得|不要|不许|不允许|不能)\s*(?:再|去|使用|调用|进行)?(?:联网|上网|在网上(?:查|搜)|外部(?:搜索|检索|查询)|网络(?:搜索|检索|查询)|公开(?:搜索|检索)|外发)` +
		`|(?:仅限|限于|只用|仅用)(?:本地|库内|内部|知识库)(?:检索|查询|搜索|资料|文档|回答|[，。！？,?!]|$)` +
		`|\b(?:(?:do not|don['’]t|never)\s+(?:use (?:the )?(?:internet|web)|search online|search the web|browse)|(?:knowledge base|local sources|internal sources) only)\b`)

// 办理个人事项、查询经办人或入口时保留在库内，单独出现业务名词仍允许查公开政策。
var workplaceRequest = regexp.MustCompile(
	`(?:我们|咱们)(?:的)?内部|(?:怎么|如何|在哪儿?|哪里)(?:查(?:询|看)?|提交|申请|办理)(?:差旅报销|报销单|年假|请假|工资条|薪资单|考勤记录|离职手续)(?:流程|手续|申请)?(?:呢|吗)?[？?。！!]*$` +
		`|(?:我(?:的|提交的|申请的)|咱们的?)(?:差旅|报销|请假|休假|年假|工资|薪资|考勤|绩效|工单|审批|采购|入职|离职)` +
		`|(?:报销|请假|休假|年假|工资条|薪资单|考勤|绩效|工单|采购|入职|离职)[^。！？?\n]{0,16}` +
		`(?:找谁|谁来?(?:审批|签字|负责|处理)|(?:哪里|哪儿|在哪|怎么|如何)(?:查|看|提交|申请|办理)|审批人|经办人|办理入口)`)

// LocalKnowledgeOnly 用于决定是否允许公开检索，不能代替知识库权限校验。
func LocalKnowledgeOnly(query string) bool {
	query = strings.TrimSpace(query)
	return localScope.MatchString(query) || noExternalSearch.MatchString(query) || workplaceRequest.MatchString(query) || HasPrivateHint(query)
}

// 只对承接上文的提问继承限制，独立问题按自己的内容判断。
var followUp = regexp.MustCompile(`(?i)^(?:那(?:么|个|这|它|还|再|要|有|如|怎|谁|下一|具体)|接下来|下一步|然后|继续|再(?:说|查|解释|详细|展开|具体|举)|上面|上述|刚才|前面|这个|这些|这种|这项|该(?:流程|项目|文档|问题)|它|what about\b|and then\b|continue\b)|^[^。！？?]{1,16}呢[？?。]*$`)

// 无主语的办理追问和改写请求只继承上一轮范围，独立发问不因此禁止联网。
var implicitFollowUp = regexp.MustCompile(
	`^(?:请问[，, ]*|请|帮我|麻烦)?(?:需要(?:哪些|什么)(?:材料|手续|文件|证明)` +
		`|(?:找谁|谁来?)(?:签字|审批|办理|负责)|多久(?:能|可以)?(?:办好|完成|到账|通过)` +
		`|(?:在哪|哪里|怎么|如何)(?:提交|申请|办理)|(?:整理|改写|汇总|转换)成(?:表格|清单|文档)` +
		`|总结一下|详细说说)(?:呢|吗)?[？?。！!]*$`)

// 只有上一问受限时才继承，明确另起主题的独立问题仍可查询公开资料。
var contextualRequest = regexp.MustCompile(
	`(?i)^(?:请问[，, ]*|请|帮我|麻烦|能不能|可以|能)?(?:把(?:刚才|上面|前面|上述|之前|这份|这个)` +
		`|(?:办理|申请|提交)?入口(?:链接|网址)?(?:发我|给我|在哪|是什么)` +
		`|(?:被)?(?:退回|驳回|拒绝)(?:后|了)?(?:怎么办|怎么处理|如何处理)` +
		`|(?:还)?(?:需要|要)?(?:补交|补充|提供)(?:什么|哪些)(?:材料|证明|文件))` +
		`|^(?:(?:can|could) you |please )?(?:summarize|translate|rephrase|explain) (?:it|that|this)\b` +
		`|^(?:where|how) (?:do|can|should) i (?:submit|send|upload|find) (?:it|that|this)[?.!]*$`)

func IsFollowUp(query string) bool {
	query = strings.TrimSpace(query)
	return followUp.MatchString(query) || implicitFollowUp.MatchString(query) || contextualRequest.MatchString(query)
}

// 仅凭字段名不能判断凭据泄露，要求同时出现赋值符号和疑似凭据值。
var credentialHint = regexp.MustCompile(`(?i)(?:api[ _-]?key|access[ _-]?token|client[ _-]?secret|password|密码|密钥)["']?\s*[:=：]\s*["']?[a-z0-9_./+~-]{6,}|https?://[^/\s@]+:[^/\s@]+@`)
var privateHint = regexp.MustCompile(`(?i)([a-z0-9._%+-]+@[a-z0-9.-]+\.[a-z]{2,}|sk[-_][a-z0-9._-]{8,}|bearer\s+[a-z0-9._-]{8,}|\b(?:localhost|(?:127|10)\.\d+\.\d+\.\d+|(?:172\.(?:1[6-9]|2\d|3[01])|192\.168|169\.254)\.\d+\.\d+)\b)`)

// 对可能的地址按 IP 语义识别回环、私网、链路本地和映射地址。
func HasPrivateHint(value string) bool {
	if privateHint.MatchString(value) || credentialHint.MatchString(value) {
		return true
	}
	if !strings.Contains(value, "::") && strings.Count(value, ":") < 7 {
		return false
	}
	for _, token := range strings.FieldsFunc(value, func(r rune) bool {
		return !strings.ContainsRune("0123456789abcdefABCDEF:.", r)
	}) {
		token = strings.Trim(token, ".")
		addr, err := netip.ParseAddr(token)
		// 仅在整串无效时尝试去掉标点，保留 ::1 等压缩地址。
		if err != nil && strings.HasPrefix(token, ":") {
			addr, err = netip.ParseAddr(token[1:])
		}
		if err != nil && strings.HasSuffix(token, ":") {
			addr, err = netip.ParseAddr(token[:len(token)-1])
		}
		if err != nil {
			continue
		}
		addr = addr.Unmap()
		if addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() || addr.IsUnspecified() {
			return true
		}
	}
	return false
}
