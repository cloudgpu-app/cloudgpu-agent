package toolkit

import (
	"fmt"
)

// 心跳 mac.toolkitStatus 的取值。
const (
	StatusOK         = "ok"         // 工具包装齐、和基线一致、没发现残留：可以上架
	StatusIncomplete = "incomplete" // 有缺的、被改过的或可疑的残留，见 toolkitMissing：不能上架
	StatusChecking   = "checking"   // 正在做退租后的全面检查（或 agent 刚启动还没检查完）：先不上架
)

// 心跳 mac.toolkitMissing 里除工具名以外的固定条目。
const (
	MissingIntegrity   = "integrity"    // 完整性基线没有、读不出来，或在租约期间被改过
	MissingCheckFailed = "check-failed" // 检查本身出错了
	persistMore        = "persistence:more"
)

// CheckInput 是一次检查的输入。
type CheckInput struct {
	Record         []byte            // 拿来比对的基线原文（开租时钉住的或磁盘上的，见 ChooseRecord）；nil = 没有
	RecordTampered bool              // 磁盘上的基线在租约期间被改过
	ExcludeUser    string            // 检查时还在的当前租户账号，不算「新账号」
	Self           map[string]string // agent 自己的文件在启动时的摘要（FileDigests）
}

// Result 是一次检查的结果。
type Result struct {
	Items   []Item   // 就绪的工具（心跳 mac.toolkit）
	Status  string   // StatusOK / StatusIncomplete
	Missing []string // 心跳 mac.toolkitMissing：工具名、integrity、persistence:<…>、check-failed；ok 时为 []
	Details []string // 每一条的原因，只进本机日志和命令行输出，不上报（可能带商家的路径）
}

// Check 做一次全面检查：
//  1. 工具在不在、租户能不能安全地用（Scan，和以前一样）；
//  2. 和完整性基线逐个比对（命令行工具比安装目录摘要，App 比签名）；
//  3. 开机自启和全局配置和基线比，找新出现的或改过的；
//  4. agent 自己的二进制、配置、LaunchDaemon 和启动时比。
//
// 全部通过才是 ok。
func (s *Scanner) Check(in CheckInput) Result {
	res := Result{Items: []Item{}, Missing: []string{}}
	var rec *Record
	if in.Record != nil {
		r, err := ParseRecord(in.Record)
		if err != nil {
			res.Details = append(res.Details, fmt.Sprintf("完整性基线读不出来：%v", err))
		} else {
			rec = r
		}
	} else {
		res.Details = append(res.Details, "没有完整性基线（"+IntegrityPath+"）：请运行 bash macos-ai-toolkit.sh 装好后自动记录")
	}

	ready := map[string]Item{}
	for _, it := range s.Scan() {
		ready[it.Name] = it
	}
	for _, t := range catalog {
		it, ok := ready[t.name]
		if !ok {
			res.Missing = append(res.Missing, t.name)
			res.Details = append(res.Details, fmt.Sprintf("%s：没装、清单里没有，或租户用不了 / 其他账号能改写（%s）", t.name, t.path))
			continue
		}
		if rec != nil {
			if err := s.verifyTool(t, rec.tool(t.name)); err != nil {
				res.Missing = append(res.Missing, t.name)
				res.Details = append(res.Details, fmt.Sprintf("%s：%v", t.name, err))
				continue
			}
		}
		res.Items = append(res.Items, it)
	}

	if rec == nil || in.RecordTampered {
		res.Missing = append(res.Missing, MissingIntegrity)
		if in.RecordTampered {
			res.Details = append(res.Details, "完整性基线在租约期间被改过或删掉了：本次按开租时的基线比对")
		}
	}

	var persist, pd []string
	if rec != nil {
		persist, pd = s.diffBaseline(rec.Persistence, in.ExcludeUser)
	}
	si, sd := diffSelf(in.Self)
	persist, pd = append(persist, si...), append(pd, sd...)
	if len(persist) > maxPersistItems {
		persist = append(persist[:maxPersistItems:maxPersistItems], persistMore)
	}
	res.Missing = append(res.Missing, persist...)
	res.Details = append(res.Details, pd...)

	res.Status = StatusOK
	if len(res.Missing) > 0 {
		res.Status = StatusIncomplete
	}
	return res
}

// FailedResult 是检查本身出错（例如 panic）时的结果：一律当 incomplete，不沿用上一次的 ok。
func FailedResult(items []Item, why string) Result {
	if items == nil {
		items = []Item{}
	}
	return Result{Items: items, Status: StatusIncomplete, Missing: []string{MissingCheckFailed}, Details: []string{why}}
}
