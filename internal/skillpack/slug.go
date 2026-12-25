package skillpack

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
	"unicode"
)

var slugPattern = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)

// IsValidSlug reports whether s is a valid safe ASCII kebab-case skill slug
// matching ^[a-z0-9]+(?:-[a-z0-9]+)*$ within the 64-byte schema limit.
func IsValidSlug(s string) bool {
	return len(s) >= 1 && len(s) <= 64 && slugPattern.MatchString(s)
}

// GenerateSlug deterministically transliterates/normalizes a Chinese, ASCII, or
// mixed display title into a safe ASCII kebab-case slug matching
// ^[a-z0-9]+(?:-[a-z0-9]+)*$ (<= 64 chars).
func GenerateSlug(title string) string {
	trimmed := strings.TrimSpace(title)
	if trimmed == "" {
		return "skill-" + shortTitleHash("")
	}

	var tokens []string
	var asciiBuf strings.Builder
	hasNonASCII := false
	hasUnmapped := false

	flushASCII := func() {
		if asciiBuf.Len() > 0 {
			tokens = append(tokens, asciiBuf.String())
			asciiBuf.Reset()
		}
	}

	for _, r := range trimmed {
		switch {
		case r >= 'A' && r <= 'Z':
			asciiBuf.WriteRune(r + ('a' - 'A'))
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			asciiBuf.WriteRune(r)
		case r < 128:
			// ASCII punctuation or whitespace acts as separator.
			flushASCII()
		default:
			hasNonASCII = true
			flushASCII()
			if py, ok := zhPinyinMap[r]; ok {
				tokens = append(tokens, py)
			} else if unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.Is(unicode.Han, r) {
				hasUnmapped = true
			}
			// Non-ASCII punctuation (e.g., 「」【】、，。) acts as separator.
		}
	}
	flushASCII()

	if len(tokens) == 0 {
		return "skill-" + shortTitleHash(trimmed)
	}

	base := strings.Join(tokens, "-")
	base = collapseHyphens(base)
	if base == "" {
		return "skill-" + shortTitleHash(trimmed)
	}

	// If any non-ASCII rune could not be transliterated, append a deterministic
	// short hash so distinct titles with unmapped characters do not collide.
	if hasNonASCII && hasUnmapped {
		suffix := shortTitleHash(trimmed)[:6]
		base = truncateSlugWithSuffix(base, suffix)
	} else if len(base) > 64 {
		suffix := shortTitleHash(trimmed)[:6]
		base = truncateSlugWithSuffix(base, suffix)
	}

	if !IsValidSlug(base) {
		return "skill-" + shortTitleHash(trimmed)
	}
	return base
}

// GenerateUniqueSlug generates a slug from title and disambiguates against
// existing slugs in a tenant when needed.
func GenerateUniqueSlug(title string, exists func(string) bool) string {
	base := GenerateSlug(title)
	if exists == nil || !exists(base) {
		return base
	}
	suffix := shortTitleHash(strings.TrimSpace(title))[:6]
	candidate := truncateSlugWithSuffix(base, suffix)
	if !exists(candidate) {
		return candidate
	}
	for i := 2; i <= 9999; i++ {
		num := itoa(i)
		candidate = truncateSlugWithSuffix(base, num)
		if !exists(candidate) {
			return candidate
		}
	}
	return "skill-" + shortTitleHash(title+"#fallback")
}

func shortTitleHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:4])
}

func collapseHyphens(s string) string {
	var b strings.Builder
	prevHyphen := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			b.WriteByte(c)
			prevHyphen = false
		} else if !prevHyphen {
			b.WriteByte('-')
			prevHyphen = true
		}
	}
	return strings.Trim(b.String(), "-")
}

func truncateSlugWithSuffix(base, suffix string) string {
	maxBase := 64 - 1 - len(suffix)
	if maxBase < 1 {
		return "skill-" + suffix
	}
	if len(base) > maxBase {
		base = strings.TrimRight(base[:maxBase], "-")
	}
	if base == "" {
		return "skill-" + suffix
	}
	return base + "-" + suffix
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [12]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

// zhPinyinMap provides deterministic, tone-free ASCII pinyin for common
// Chinese workplace, office, business, engineering, and everyday characters so
// Chinese skill names produce readable, valid Codex skill directory slugs.
var zhPinyinMap = map[rune]string{
	'客': "ke", '户': "hu", '晨': "chen", '会': "hui", '议': "yi", '纪': "ji",
	'要': "yao", '助': "zhu", '手': "shou", '文': "wen", '档': "dang", '点': "dian",
	'提': "ti", '取': "qu", '摘': "zhai", '总': "zong", '结': "jie", '汇': "hui",
	'报': "bao", '周': "zhou", '日': "ri", '月': "yue", '年': "nian", '季': "ji",
	'度': "du", '简': "jian", '通': "tong", '知': "zhi", '公': "gong", '告': "gao",
	'邮': "you", '件': "jian", '信': "xin", '息': "xi", '消': "xiao", '跟': "gen",
	'进': "jin", '表': "biao", '格': "ge", '清': "qing", '单': "dan", '任': "ren",
	'务': "wu", '待': "dai", '办': "ban", '项': "xiang", '目': "mu", '管': "guan",
	'理': "li", '计': "ji", '划': "hua", '排': "pai", '期': "qi", '甘': "gan",
	'特': "te", '图': "tu", '流': "liu", '程': "cheng", '审': "shen", '批': "pi",
	'核': "he", '查': "cha", '验': "yan", '收': "shou", '交': "jiao", '付': "fu",
	'复': "fu", '盘': "pan", '分': "fen", '析': "xi", '诊': "zhen", '断': "duan",
	'优': "you", '化': "hua", '改': "gai", '版': "ban", '本': "ben", '升': "sheng",
	'级': "ji", '发': "fa", '布': "bu", '上': "shang", '线': "xian", '下': "xia",
	'架': "jia", '撤': "che", '回': "hui", '滚': "gun", '更': "geng", '新': "xin",
	'销': "xiao", '售': "shou", '商': "shang", '机': "ji", '索': "suo", '潜': "qian",
	'在': "zai", '拜': "bai", '访': "fang", '联': "lian", '系': "xi", '沟': "gou",
	'话': "hua", '术': "shu", '合': "he", '同': "tong", '法': "fa", '条': "tiao",
	'款': "kuan", '风': "feng", '险': "xian", '预': "yu", '警': "jing", '控': "kong",
	'财': "cai", '账': "zhang", '对': "dui", '算': "suan", '费': "fei", '用': "yong",
	'成': "cheng", '利': "li", '润': "run", '毛': "mao", '税': "shui", '票': "piao",
	'订': "ding", '货': "huo", '库': "ku", '存': "cun", '仓': "cang", '储': "chu",
	'物': "wu", '供': "gong", '应': "ying", '链': "lian", '采': "cai", '购': "gou",
	'质': "zhi", '检': "jian", '退': "tui", '换': "huan", '后': "hou", '工': "gong",
	'服': "fu", '人': "ren", '力': "li", '招': "zhao", '聘': "pin", '历': "li",
	'面': "mian", '试': "shi", '入': "ru", '职': "zhi", '培': "pei", '训': "xun",
	'考': "kao", '勤': "qin", '绩': "ji", '效': "xiao", '薪': "xin", '资': "zi",
	'岗': "gang", '位': "wei", '品': "pin", '牌': "pai", '市': "shi", '场': "chang",
	'营': "ying", '推': "tui", '广': "guang", '投': "tou", '放': "fang", '案': "an",
	'策': "ce", '略': "lue", '竞': "jing", '研': "yan", '调': "diao", '问': "wen",
	'卷': "juan", '谈': "tan", '评': "ping", '论': "lun", '反': "fan", '馈': "kui",
	'满': "man", '意': "yi", '诉': "su", '处': "chu", '数': "shu", '据': "ju",
	'看': "kan", '板': "ban", '指': "zhi", '标': "biao", '统': "tong", '趋': "qu",
	'势': "shi", '异': "yi", '常': "chang", '监': "jian", '测': "ce", '障': "zhang",
	'故': "gu", '修': "xiu", '定': "ding", '志': "zhi", '追': "zhui", '踪': "zong",
	'性': "xing", '能': "neng", '压': "ya", '代': "dai", '码': "ma", '重': "chong",
	'构': "gou", '元': "yuan", '集': "ji", '自': "zi", '动': "dong", '脚': "jiao",
	'部': "bu", '署': "shu", '运': "yun", '维': "wei", '巡': "xun", '备': "bei",
	'份': "fen", '恢': "hui", '安': "an", '全': "quan", '漏': "lou", '洞': "dong",
	'扫': "sao", '描': "miao", '权': "quan", '限': "xian", '密': "mi", '钥': "yao",
	'凭': "ping", '证': "zheng", '网': "wang", '关': "guan", '接': "jie", '口': "kou",
	'协': "xie", '模': "mo", '型': "xing", '示': "shi", '词': "ci", '智': "zhi",
	'体': "ti", '技': "ji", '包': "bao", '插': "cha", '配': "pei", '置': "zhi",
	'步': "bu", '导': "dao", '出': "chu", '转': "zhuan", '式': "shi", '洗': "xi",
	'比': "bi", '较': "jiao", '差': "cha", '并': "bing", '拆': "chai", '搜': "sou",
	'答': "da", '识': "shi", '百': "bai", '科': "ke", '说': "shuo", '明': "ming",
	'书': "shu", '南': "nan", '册': "ce", '教': "jiao", '范': "fan", '例': "li",
	'样': "yang", '块': "kuai", '写': "xie", '作': "zuo", '编': "bian", '辑': "ji",
	'校': "jiao", '色': "se", '翻': "fan", '译': "yi", '英': "ying", '中': "zhong",
	'双': "shuang", '语': "yu", '多': "duo", '言': "yan", '演': "yan", '讲': "jiang",
	'稿': "gao", '幻': "huan", '灯': "deng", '片': "pian", '海': "hai", '生': "sheng",
	'创': "chuang", '设': "she", '美': "mei", '视': "shi", '觉': "jue", '音': "yin",
	'频': "pin", '录': "lu", '字': "zi", '幕': "mu", '截': "jie", '跨': "kua",
	'境': "jing", '电': "dian", '选': "xuan", '价': "jia", '卖': "mai", '买': "mai",
	'家': "jia", '店': "dian", '铺': "pu", '站': "zhan", '外': "wai", '国': "guo",
	'内': "nei", '亚': "ya", '马': "ma", '逊': "xun", '钉': "ding", '企': "qi",
	'微': "wei", '飞': "fei", '群': "qun", '聊': "liao", '一': "yi", '二': "er",
	'三': "san", '四': "si", '五': "wu", '六': "liu", '七': "qi", '八': "ba",
	'九': "jiu", '十': "shi", '零': "ling", '千': "qian", '万': "wan", '个': "ge",
	'大': "da", '小': "xiao", '高': "gao", '低': "di", '快': "kuai", '速': "su",
	'轻': "qing", '量': "liang", '精': "jing", '准': "zhun", '深': "shen", '极': "ji",
	'超': "chao", '专': "zhuan", '业': "ye", '团': "tuan", '队': "dui", '门': "men",
	'员': "yuan", '经': "jing", '老': "lao", '今': "jin", '天': "tian", '昨': "zuo",
	'每': "mei", '早': "zao", '晚': "wan", '午': "wu", '时': "shi", '间': "jian",
	'主': "zhu", '题': "ti", '心': "xin", '键': "jian", '首': "shou", '先': "xian",
	'次': "ci", '最': "zui", '佳': "jia", '实': "shi", '践': "jian", '巧': "qiao",
	'方': "fang", '规': "gui", '则': "ze", '政': "zheng", '制': "zhi", '红': "hong",
	'白': "bai", '黑': "hei", '蓝': "lan", '绿': "lv", '黄': "huang", '金': "jin",
	'银': "yin", '名': "ming", '称': "cheng", '号': "hao", '址': "zhi", '源': "yuan",
	'根': "gen", '依': "yi", '按': "an", '照': "zhao", '帮': "bang", '我': "wo",
	'你': "ni", '他': "ta", '她': "ta", '们': "men", '的': "de", '和': "he",
	'与': "yu", '及': "ji", '或': "huo", '到': "dao", '从': "cong", '把': "ba",
	'给': "gei", '为': "wei", '做': "zuo", '读': "du", '找': "zhao", '建': "jian",
	'立': "li", '增': "zeng", '加': "jia", '删': "shan", '除': "chu", '开': "kai",
	'启': "qi", '闭': "bi", '停': "ting", '止': "zhi", '执': "zhi", '行': "xing",
	'跑': "pao", '送': "song", '保': "bao", '留': "liu", '整': "zheng", '归': "gui",
	'纳': "na", '类': "lei", '签': "qian", '打': "da", '印': "yin", '览': "lan",
	'展': "zhan", '绘': "hui", '画': "hua", '估': "gu", '判': "pan", '决': "jue",
	'醒': "xing", '催': "cui", '督': "du", '台': "tai", '区': "qu", '域': "yu",
	'城': "cheng", '省': "sheng", '县': "xian", '地': "di", '学': "xue", '习': "xi",
	'笔': "bi", '记': "ji", '卡': "ka", '思': "si", '脑': "nao", '框': "kuang",
	'具': "ju", '箱': "xiang", '器': "qi", '仪': "yi", '室': "shi", '厅': "ting",
	'院': "yuan", '所': "suo", '司': "si", '厂': "chang", '别': "bie", '态': "tai",
	'状': "zhuang", '况': "kuang", '情': "qing", '景': "jing", '环': "huan", '果': "guo",
	'产': "chan", '原': "yuan", '因': "yin", '影': "ying", '响': "xiang", '益': "yi",
	'值': "zhi", '率': "lv", '额': "e", '均': "jun", '平': "ping", '峰': "feng",
	'谷': "gu", '底': "di", '顶': "ding", '边': "bian", '界': "jie", '尾': "wei",
	'头': "tou", '左': "zuo", '右': "you", '前': "qian", '正': "zheng", '负': "fu",
	'真': "zhen", '假': "jia", '空': "kong", '半': "ban", '轮': "lun", '阶': "jie",
	'段': "duan", '骤': "zhou", '节': "jie", '章': "zhang", '篇': "pian", '页': "ye",
	'列': "lie", '栏': "lan", '树': "shu", '谱': "pu", '像': "xiang", '声': "sheng",
	'乐': "yue", '歌': "ge", '刊': "kan", '杂': "za", '闻': "wen", '讯': "xun",
	'料': "liao", '素': "su", '材': "cai", '夹': "jia", '径': "jing", '簿': "bu",
	'宗': "zong", '约': "yue", '令': "ling", '函': "han", '传': "chuan", '句': "ju",
	'纲': "gang", '领': "ling", '旨': "zhi", '义': "yi", '含': "han", '解': "jie",
	'释': "shi", '注': "zhu", '赞': "zan", '赏': "shang", '荐': "jian", '择': "ze",
	'挑': "tiao", '筛': "shai", '滤': "lv", '序': "xu", '组': "zu", '派': "pai",
	'移': "yi", '迁': "qian", '贴': "tie", '剪': "jian", '切': "qie", '拼': "pin",
	'嵌': "qian", '填': "tian", '充': "chong", '补': "bu", '齐': "qi", '纠': "jiu",
	'错': "cuo", '饰': "shi", '繁': "fan", '缩': "suo", '扩': "kuo", '延': "yan",
	'伸': "shen", '封': "feng", '装': "zhuang", '卸': "xie", '载': "zai", '挂': "gua",
	'连': "lian", '阻': "zu", '拦': "lan", '禁': "jin", '允': "yun", '许': "xu",
	'授': "shou", '冻': "dong", '激': "ji", '活': "huo", '登': "deng", '绑': "bang",
	'刷': "shua", '缓': "huan", '热': "re", '冷': "leng", '顿': "dun", '暂': "zan",
	'继': "ji", '续': "xu", '完': "wan", '毕': "bi", '终': "zhong", '失': "shi",
	'败': "bai", '功': "gong", '胜': "sheng", '赢': "ying", '输': "shu", '亏': "kui",
	'盈': "ying", '余': "yu", '缺': "que", '少': "shao", '减': "jian", '涨': "zhang",
	'跌': "die", '降': "jiang", '浮': "fu", '稳': "wen", '变': "bian", '似': "si",
	'近': "jin", '远': "yuan", '长': "chang", '短': "duan", '宽': "kuan", '窄': "zhai",
	'厚': "hou", '薄': "bao", '浅': "qian", '粗': "cu", '细': "xi", '强': "qiang",
	'弱': "ruo", '硬': "ying", '软': "ruan", '难': "nan", '易': "yi", '纯': "chun",
	'净': "jing", '暗': "an", '亮': "liang", '晰': "xi", '糊': "hu", '急': "ji",
	'紧': "jin", '松': "song", '迟': "chi", '久': "jiu", '临': "lin", '永': "yong",
	'恒': "heng", '灵': "ling", '妙': "miao", '好': "hao", '坏': "huai", '劣': "lie",
	'良': "liang", '棒': "bang", '酷': "ku", '炫': "xuan", '潮': "chao", '萌': "meng",
	'暖': "nuan", '甜': "tian", '辣': "la", '鲜': "xian", '香': "xiang", '味': "wei",
	'餐': "can", '食': "shi", '饮': "yin", '茶': "cha", '酒': "jiu", '水': "shui",
	'花': "hua", '草': "cao", '木': "mu", '山': "shan", '河': "he", '云': "yun",
	'雨': "yu", '雪': "xue", '星': "xing", '光': "guang", '火': "huo", '雷': "lei",
	'气': "qi", '春': "chun", '夏': "xia", '秋': "qiu", '冬': "dong", '东': "dong",
	'西': "xi", '北': "bei", '央': "yang", '龙': "long", '凤': "feng", '虎': "hu",
	'鹰': "ying", '猫': "mao", '狗': "gou", '鱼': "yu", '鸟': "niao", '车': "che",
	'船': "chuan", '航': "hang", '铁': "tie", '路': "lu", '桥': "qiao", '楼': "lou",
	'房': "fang", '屋': "wu", '园': "yuan", '医': "yi", '药': "yao", '健': "jian",
	'康': "kang", '育': "yu", '游': "you", '戏': "xi", '旅': "lv", '住': "zhu",
	'宿': "su", '娱': "yu", '剧': "ju", '番': "fan", '漫': "man", '播': "bo",
	'直': "zhi", '帖': "tie", '博': "bo", '圈': "quan", '友': "you", '粉': "fen",
	'丝': "si", '达': "da", '爆': "bao", '榜': "bang", '官': "guan", '私': "si",
	'共': "gong", '享': "xiang", '伴': "ban", '伙': "huo", '盟': "meng", '社': "she",
	'坛': "tan", '吧': "ba", '道': "dao",
}
