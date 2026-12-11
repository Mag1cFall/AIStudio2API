package egress

// countryLocaleTable 按升序保存 285 条 CLDR ISO-3166 两位国家代码到默认语言或完整区域标签的定长 8 字节记录
// 每条为 2 字节国家码加 6 字节右补空格的值，不含连字符时拼为 <语言>-<国家>
const countryLocaleTable = "" +
	"ACen    ADca    AEar    AFfa    AGen    AIen    ALsq    AMhy    ANen    AOpt    " +
	"AQund   ARes    ASsm    ATde    AUen    AWnl    AXsv    AZaz    BAbs    BBen    " +
	"BDbn    BEnl    BFfr    BGbg    BHar    BIrn    BJfr    BLfr    BMen    BNms    " +
	"BOes    BQpap   BRpt    BSen    BTdz    BUmy-MM BVund   BWen    BYbe    BZen    " +
	"CAen    CCen    CDsw    CFfr    CGfr    CHde    CIfr    CKen    CLes    CMfr    " +
	"CNzh    COes    CPund   CQen    CRes    CSen    CTen-KI CUes    CVpt    CWpap   " +
	"CXen    CYel    CZcs    DDde-DE DEde    DGen    DJaa    DKda    DMen    DOes    " +
	"DYfr-BJ DZar    EAes    ECes    EEet    EGar    EHar    ERti    ESes    ETam    " +
	"EZde    FIfi    FJen    FKen    FMen    FOfo    FQen    FRfr    FXfr-FR GAfr    " +
	"GBen    GDen    GEka    GFfr    GGen    GHak    GIen    GLkl    GMen    GNfr    " +
	"GPfr    GQes    GRel    GSund   GTes    GUen    GWpt    GYen    HKzh    HMund   " +
	"HNes    HRhr    HTht    HUhu    HVfr-BF ICes    IDid    IEen    ILhe    IMen    " +
	"INhi    IOen    IQar    IRfa    ISis    ITit    JEen    JMen    JOar    JPja    " +
	"JTen-UM KEsw    KGky    KHkm    KIen    KMar    KNen    KPko    KRko    KWar    " +
	"KYen    KZru    LAlo    LBar    LCen    LIde    LKsi    LRen    LSst    LTlt    " +
	"LUfr    LVlv    LYar    MAar    MCfr    MDro    MEsr    MFfr    MGmg    MHen    " +
	"MIen-UM MKmk    MLbm    MMmy    MNmn    MOzh    MPen    MQfr    MRar    MSen    " +
	"MTmt    MUmfe   MVdv    MWen    MXes    MYms    MZpt    NAaf    NCfr    NEha    " +
	"NFen    NGen    NHbi-VU NIes    NLnl    NOnb    NPne    NQund-AQNRen    NTen    " +
	"NUen    NZen    OMar    PAes    PCen    PEes    PFfr    PGtpi   PHfil   PKur    " +
	"PLpl    PMfr    PNen    PRes    PSar    PTpt    PUen-UM PWpau   PYgn    PZes-PA " +
	"QAar    REfr    RHsn-ZW ROro    RSsr    RUru    RWrw    SAar    SBen    SCfr    " +
	"SDar    SEsv    SGen    SHen    SIsl    SJnb    SKsk    SLen    SMit    SNfr    " +
	"SOso    SRnl    SSen    STpt    SUen    SVes    SXen    SYar    SZen    TAen    " +
	"TCen    TDfr    TFfr    TGfr    THth    TJtg    TKtkl   TLpt    TMtk    TNar    " +
	"TOto    TPpt-TL TRtr    TTen    TVtvl   TWzh    TZsw    UAuk    UGsw    UKen-GB " +
	"UMen    UNen    USen    UYes    UZuz    VAit    VCen    VDvi-VN VEes    VGen    " +
	"VIen    VNvi    VUbi    WFfr    WKen-UM WSsm    XKsq    YDar-YE YEar    YTfr    " +
	"YUen    ZAen    ZMen    ZRsw-CD ZWsn    "

// numericCountryTable 按升序保存 261 条 UN M.49 三位数字国家代码到两位国家代码的定长 5 字节记录
const numericCountryTable = "" +
	"004AF008AL010AQ012DZ016AS020AD024AO028AG031AZ032AR036AU040AT044BS048BH050BD051AM" +
	"052BB056BE060BM064BT068BO070BA072BW074BV076BR084BZ086IO090SB092VG096BN100BG104MM" +
	"108BI112BY116KH120CM124CA132CV136KY140CF144LK148TD152CL156CN158TW162CX166CC170CO" +
	"174KM175YT178CG180CD184CK188CR191HR192CU196CY203CZ204BJ208DK212DM214DO218EC222SV" +
	"226GQ230ET231ET232ER233EE234FO238FK239GS242FJ246FI248AX249FX250FR254GF258PF260TF" +
	"262DJ266GA268GE270GM275PS276DE278DD280DE288GH292GI296KI300GR304GL308GD312GP316GU" +
	"320GT324GN328GY332HT334HM336VA340HN344HK348HU352IS356IN360ID364IR368IQ372IE376IL" +
	"380IT384CI388JM392JP398KZ400JO404KE408KP410KR414KW417KG418LA422LB426LS428LV430LR" +
	"434LY438LI440LT442LU446MO450MG454MW458MY462MV466ML470MT474MQ478MR480MU484MX492MC" +
	"496MN498MD499ME500MS504MA508MZ512OM516NA520NR524NP528NL530AN531CW533AW534SX535BQ" +
	"536NT540NC548VU554NZ558NI562NE566NG570NU574NF578NO580MP581UM583FM584MH585PW586PK" +
	"591PA598PG600PY604PE608PH612PN616PL620PT624GW626TL630PR634QA638RE642RO643RU646RW" +
	"652BL654SH659KN660AI662LC663MF666PM670VC674SM678ST682SA686SN688RS690SC694SL702SG" +
	"703SK704VN705SI706SO710ZA716ZW720YD724ES728SS729SD732EH736SD740SR744SJ748SZ752SE" +
	"756CH760SY762TJ764TH768TG772TK776TO780TT784AE788TN792TR795TM796TC798TV800UG804UA" +
	"807MK810SU818EG826GB831GG832JE833IM834TZ840US850VI854BF858UY860UZ862VE876WF882WS" +
	"886YE887YE891CS894ZM983XK"

// resolveCountry 把两位字母或三位数字国家代码解析为规范两位国家代码与 CLDR 最可能的语言标签
func resolveCountry(raw string) (country, locale string, ok bool) {
	if len(raw) == 3 && raw[0] >= '0' && raw[0] <= '9' && raw[1] >= '0' && raw[1] <= '9' && raw[2] >= '0' && raw[2] <= '9' {
		alpha, found := lookupFixed(numericCountryTable, 5, 3, raw)
		if !found {
			return "", "", false
		}
		raw = alpha
	}
	if len(raw) != 2 {
		return "", "", false
	}
	a, b := raw[0], raw[1]
	if a >= 'a' && a <= 'z' {
		a -= 'a' - 'A'
	}
	if b >= 'a' && b <= 'z' {
		b -= 'a' - 'A'
	}
	code := string([]byte{a, b})
	entry, found := lookupFixed(countryLocaleTable, 8, 2, code)
	if !found {
		return "", "", false
	}
	for len(entry) > 0 && entry[len(entry)-1] == ' ' {
		entry = entry[:len(entry)-1]
	}
	for i := 0; i < len(entry); i++ {
		if entry[i] == '-' {
			return code, entry, true
		}
	}
	return code, entry + "-" + code, true
}

// lookupFixed 在升序定长记录字符串中二分查找前 keyLen 字节等于 key 的条目，返回其值部分
func lookupFixed(table string, stride, keyLen int, key string) (string, bool) {
	lo, hi := 0, len(table)/stride
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		off := mid * stride
		k := table[off : off+keyLen]
		if k < key {
			lo = mid + 1
		} else if k > key {
			hi = mid
		} else {
			return table[off+keyLen : off+stride], true
		}
	}
	return "", false
}
