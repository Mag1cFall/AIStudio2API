// dom.js 按 Firefox 形状表为单个 Realm 生成 Window、WebIDL 接口对象、原型链与宿主实例
// 共享边界：外层无状态常量、算法与成员派发表在分片内仅创建一次；通过模块级指针 R 切换活动 Realm，各 Realm 独占原型、构造器与单例表
// 依据见 aistudio/waa/waa.md「4. Firefox 宿主与键顺序」
(() => {
  'use strict';
  // ES 为 SpiderMonkey 原生内建构造器集合，直接复用引擎自身实现而非生成 WebIDL 包装类
  const ES = new Set(['Object', 'Function', 'Array', 'Boolean', 'Date', 'Number', 'String', 'RegExp', 'Error', 'InternalError', 'AggregateError', 'EvalError', 'RangeError', 'ReferenceError', 'SuppressedError', 'SyntaxError', 'TypeError', 'URIError', 'ArrayBuffer', 'SharedArrayBuffer', 'Int8Array', 'Uint8Array', 'Int16Array', 'Uint16Array', 'Int32Array', 'Uint32Array', 'Float32Array', 'Float64Array', 'Uint8ClampedArray', 'BigInt64Array', 'BigUint64Array', 'Float16Array', 'BigInt', 'Map', 'Set', 'WeakMap', 'WeakSet', 'DataView', 'Symbol', 'Promise', 'Proxy', 'FinalizationRegistry', 'WeakRef', 'Iterator', 'DisposableStack', 'AsyncDisposableStack']);
  // overloaded 与 overloadedObj 标记存在多个 WebIDL 重载签名的成员，参数数不匹配时抛重载错误
  // overloadedObj 供 C++ registerProtoSpec 查表
  const overloaded = new Set(['Window.postMessage']);
  const overloadedObj = Object.assign(Object.create(null), { 'Window.postMessage': true });
  const inputKeys = { Control: { code: 'ControlLeft', keyCode: 17, location: 1, modifier: true }, v: { code: 'KeyV', keyCode: 86, location: 0, modifier: false } };
  // transientActivationMs 为用户瞬时激活窗口时长（单位 ms），与 Firefox 5 秒窗口一致
  // 依据见 aistudio/waa/waa.md「5. 提示词、事件与受保护请求 / 事件语义」
  const transientActivationMs = 5000;
  // passiveTypes 在 window、document、html 与 body 上未显式传 passive 时默认按 passive: true 注册
  const passiveTypes = new Set(['touchstart', 'touchmove', 'wheel', 'mousewheel', 'DOMMouseScroll', 'MozMousePixelScroll']);
  const serializableInterfaces = new Set(['Blob', 'File', 'FileList', 'ImageData', 'ImageBitmap', 'DOMException', 'DOMRect', 'DOMRectReadOnly', 'DOMPoint', 'DOMPointReadOnly', 'DOMQuad', 'DOMMatrix', 'DOMMatrixReadOnly', 'CryptoKey']);
  const nativeErrorNames = new Set(['EvalError', 'RangeError', 'ReferenceError', 'SyntaxError', 'TypeError', 'URIError']);
  const voidElements = new Set(['area', 'base', 'basefont', 'bgsound', 'br', 'col', 'embed', 'frame', 'hr', 'img', 'input', 'keygen', 'link', 'meta', 'param', 'source', 'track', 'wbr']);
  const rawTextElements = new Set(['style', 'script', 'xmp', 'iframe', 'noembed', 'noframes', 'plaintext', 'noscript']);
  const domExceptionCodes = { IndexSizeError: 1, HierarchyRequestError: 3, WrongDocumentError: 4, InvalidCharacterError: 5, NoModificationAllowedError: 7, NotFoundError: 8, NotSupportedError: 9, InUseAttributeError: 10, InvalidStateError: 11, SyntaxError: 12, InvalidModificationError: 13, NamespaceError: 14, InvalidAccessError: 15, TypeMismatchError: 17, SecurityError: 18, NetworkError: 19, AbortError: 20, URLMismatchError: 21, QuotaExceededError: 22, TimeoutError: 23, InvalidNodeTypeError: 24, DataCloneError: 25 };
  const pairIterables = new Set(['URLSearchParams', 'Headers', 'FormData']);
  const urlFields = ['href', 'origin', 'protocol', 'username', 'password', 'host', 'hostname', 'port', 'pathname', 'search', 'hash'];
  const integerArrays = new Set(['Int8Array', 'Uint8Array', 'Uint8ClampedArray', 'Int16Array', 'Uint16Array', 'Int32Array', 'Uint32Array', 'BigInt64Array', 'BigUint64Array']);
  const digestNames = { 'SHA-1': 'SHA-1', 'SHA-256': 'SHA-256', 'SHA-384': 'SHA-384', 'SHA-512': 'SHA-512' };
  const eventInterfaces = { event: 'Event', events: 'Event', htmlevents: 'Event', svgevents: 'Event', uievent: 'UIEvent', uievents: 'UIEvent', mouseevent: 'MouseEvent', mouseevents: 'MouseEvent', keyboardevent: 'KeyboardEvent', focusevent: 'FocusEvent', customevent: 'CustomEvent', messageevent: 'MessageEvent', compositionevent: 'CompositionEvent', dragevent: 'DragEvent', beforeunloadevent: 'BeforeUnloadEvent', hashchangeevent: 'HashChangeEvent', popstateevent: 'PopStateEvent', storageevent: 'StorageEvent', textevent: 'CompositionEvent', svgzoomevents: 'Event', devicemotionevent: 'DeviceMotionEvent', deviceorientationevent: 'DeviceOrientationEvent', scrollareaevent: 'Event', simplegestureevent: 'SimpleGestureEvent', xulcommandevent: 'XULCommandEvent', commandevent: 'Event', notifypaintevent: 'Event', timeevent: 'TimeEvent', mutationevent: 'MutationEvent', mutationevents: 'MutationEvent' };
  const mediaLengthUnits = { px: 1, em: 16, rem: 16, in: 96, cm: 96 / 2.54, mm: 96 / 25.4, pt: 96 / 72, pc: 16 };
  const mediaResolutionUnits = { dppx: 1, x: 1, dpi: 1 / 96, dpcm: 2.54 / 96 };
  const noopFn = function () {};
  const isDigits = text => {
    if (!text.length) return false;
    for (let i = 0; i < text.length; i++) {
      const c = text.charCodeAt(i);
      if (c < 48 || c > 57) return false;
    }
    return true;
  };
  const isCSSSpace = code => code === 32 || code === 9 || code === 10 || code === 13 || code === 12;
  const trimCSSSpace = text => {
    let start = 0;
    let end = text.length;
    while (start < end && isCSSSpace(text.charCodeAt(start))) start++;
    while (end > start && isCSSSpace(text.charCodeAt(end - 1))) end--;
    return start === 0 && end === text.length ? text : text.slice(start, end);
  };
  const asciiLower = text => {
    for (let i = 0; i < text.length; i++) {
      const code = text.charCodeAt(i);
      if (code >= 65 && code <= 90) return text.replace(/[A-Z]/g, ch => String.fromCharCode(ch.charCodeAt(0) + 32));
    }
    return text;
  };
  const isSimpleTag = text => {
    const len = text.length;
    if (len === 0) return false;
    const c0 = text.charCodeAt(0);
    if (!((c0 >= 97 && c0 <= 122) || (c0 >= 65 && c0 <= 90))) return false;
    for (let i = 1; i < len; i++) {
      const c = text.charCodeAt(i);
      if (!((c >= 97 && c <= 122) || (c >= 65 && c <= 90) || (c >= 48 && c <= 57) || c === 45 || c === 95)) return false;
    }
    return true;
  };
  const escapeText = text => text.replace(/&/g, '&amp;').replace(/\u00a0/g, '&nbsp;').replace(/</g, '&lt;').replace(/>/g, '&gt;');
  const escapeAttribute = text => escapeText(text).replace(/"/g, '&quot;');
  const blobType = type => {
    const text = type === undefined ? '' : String(type);
    return /^[\u0020-\u007e]*$/.test(text) ? text.toLowerCase() : '';
  };
  const pixels = value => { const match = /^([\d.]+)px$/.exec(String(value || '')); return match ? Number(match[1]) : null; };
  const urlOrigin = text => {
    const match = /^([a-z][a-z0-9+.-]*):\/\/([^/?#\\]+)/i.exec(text);
    if (!match) return null;
    const scheme = match[1].toLowerCase();
    let hostPart = match[2].replace(/^[^@]*@/, '').toLowerCase();
    if ((scheme === 'https' && hostPart.endsWith(':443')) || (scheme === 'http' && hostPart.endsWith(':80'))) hostPart = hostPart.replace(/:\d+$/, '');
    return scheme + '://' + hostPart;
  };
  // 以下 6 个函数逐槽位复现 Firefox PLDHashTable 与 nsStringHashKey，使 Storage 键枚举与 key(index) 顺序与真实 Firefox 一致
  // - keyHash：以黄金比例乘数 0x9E3779B9 滚动异或并终乘扰动；保留 0 为空槽、1 为墓碑、bit 0 为冲突标记，有效哈希为 >= 2 的偶数
  // - tableSlot/tableResize/tableAdd/tableRemove：双重散列开放寻址
  //   初槽 hash >>> (32 - log2)，奇数步长 (hash & mask) | 1 向低位递减探测
  // - 扩缩容阈值：初始 log2=3（8 槽），已用加墓碑达 3/4 时扩容（墓碑已达 1/4 则同容重排），墓碑达 1/4 或容量 > 8 且条目 <= 1/4 时收缩
  // 依据见 aistudio/waa/waa.md「4. Firefox 宿主与键顺序 / 宿主对象行为」
  const keyHash = key => {
    let hash = 0;
    for (let index = 0; index < key.length; index++) hash = Math.imul(0x9E3779B9, ((hash << 5) | (hash >>> 27)) ^ key.charCodeAt(index));
    hash = Math.imul(hash, 0x9E3779B9) >>> 0;
    if (hash < 2) hash = (hash - 2) >>> 0;
    return (hash & ~1) >>> 0;
  };
  const keyTable = log2 => ({ log2, hashes: new Array(2 ** log2).fill(0), keys: new Array(2 ** log2).fill(null), count: 0, removed: 0 });
  const tableSlot = (table, key, hash, adding) => {
    const mask = table.hashes.length - 1;
    const step = (hash & mask) | 1;
    let index = hash >>> (32 - table.log2);
    let removed = -1;
    for (;;) {
      const stored = table.hashes[index];
      if (stored === 0) return adding && removed >= 0 ? removed : index;
      if (stored > 1 && (stored & ~1) >>> 0 === hash && table.keys[index] === key) return index;
      if (adding && removed < 0) {
        if (stored === 1) removed = index;
        else table.hashes[index] = (stored | 1) >>> 0;
      }
      index = (index - step) & mask;
    }
  };
  const tableResize = (table, log2) => {
    const { hashes, keys } = table;
    Object.assign(table, keyTable(log2), { count: table.count });
    const mask = table.hashes.length - 1;
    for (let index = 0; index < hashes.length; index++) {
      if (hashes[index] < 2) continue;
      const hash = (hashes[index] & ~1) >>> 0;
      const step = (hash & mask) | 1;
      let slot = hash >>> (32 - log2);
      while (table.hashes[slot] > 1) {
        table.hashes[slot] = (table.hashes[slot] | 1) >>> 0;
        slot = (slot - step) & mask;
      }
      table.hashes[slot] = hash;
      table.keys[slot] = keys[index];
    }
  };
  const tableAdd = (table, key) => {
    const capacity = table.hashes.length;
    if (table.count + table.removed >= capacity - (capacity >> 2)) tableResize(table, table.log2 + (table.removed >= capacity >> 2 ? 0 : 1));
    let hash = keyHash(key);
    const index = tableSlot(table, key, hash, true);
    if (table.hashes[index] > 1) return;
    if (table.hashes[index] === 1) {
      table.removed--;
      hash = (hash | 1) >>> 0;
    }
    table.hashes[index] = hash;
    table.keys[index] = key;
    table.count++;
  };
  const tableRemove = (table, key) => {
    const index = tableSlot(table, key, keyHash(key), false);
    if (table.hashes[index] < 2) return;
    if (table.hashes[index] & 1) {
      table.hashes[index] = 1;
      table.removed++;
    } else table.hashes[index] = 0;
    table.keys[index] = null;
    table.count--;
    const capacity = table.hashes.length;
    if (table.removed >= capacity >> 2 || (capacity > 8 && table.count <= capacity >> 2)) tableResize(table, Math.max(3, Math.ceil(Math.log2(Math.ceil(table.count * 4 / 3)))));
  };
  const parseMediaFeature = text => {
    const trimmed = trimCSSSpace(text);
    if (trimmed.length < 3 || trimmed.charCodeAt(0) !== 40 || trimmed.charCodeAt(trimmed.length - 1) !== 41) return null;
    const inner = trimCSSSpace(trimmed.slice(1, -1));
    if (!inner) return null;
    const colon = inner.indexOf(':');
    const rawName = colon < 0 ? inner : trimCSSSpace(inner.slice(0, colon));
    if (!rawName) return null;
    for (let i = 0; i < rawName.length; i++) {
      const c = rawName.charCodeAt(i);
      if (!((c >= 97 && c <= 122) || (c >= 65 && c <= 90) || (c >= 48 && c <= 57) || c === 45)) return null;
    }
    const name = asciiLower(rawName);
    if (colon < 0) return { name, val: null, canon: '(' + name + ')' };
    const rawVal = trimCSSSpace(inner.slice(colon + 1));
    if (!rawVal) return null;
    for (let i = 0; i < rawVal.length; i++) {
      const c = rawVal.charCodeAt(i);
      if (c === 40 || c === 41 || c === 58) return null;
    }
    const val = asciiLower(rawVal);
    return { name, val, canon: '(' + name + ': ' + val + ')' };
  };
  const parseMediaDimension = val => {
    let i = 0;
    const len = val.length;
    if (i < len && (val.charCodeAt(i) === 43 || val.charCodeAt(i) === 45)) i++;
    let digits = 0;
    while (i < len && val.charCodeAt(i) >= 48 && val.charCodeAt(i) <= 57) { i++; digits++; }
    if (i + 1 < len && val.charCodeAt(i) === 46 && val.charCodeAt(i + 1) >= 48 && val.charCodeAt(i + 1) <= 57) {
      i++;
      while (i < len && val.charCodeAt(i) >= 48 && val.charCodeAt(i) <= 57) { i++; digits++; }
    }
    if (digits === 0) return null;
    if (i < len && val.charCodeAt(i) === 101) {
      let j = i + 1;
      if (j < len && (val.charCodeAt(j) === 43 || val.charCodeAt(j) === 45)) j++;
      let expDigits = 0;
      while (j < len && val.charCodeAt(j) >= 48 && val.charCodeAt(j) <= 57) { j++; expDigits++; }
      if (expDigits > 0) i = j;
    }
    const num = Number(val.slice(0, i));
    if (!Number.isFinite(num)) return null;
    return { num, unit: val.slice(i) };
  };
  const has = (flags, flag) => flags.indexOf(flag) >= 0;
  const memberTable = table => {
    const result = Object.create(null);
    for (const key of Object.keys(table)) {
      const dot = key.indexOf('.');
      const iface = key.slice(0, dot);
      (result[iface] || (result[iface] = Object.create(null)))[key.slice(dot + 1)] = table[key];
    }
    return result;
  };
  const lookupMember = (table, indexed, declared, iface, name) => {
    if (indexed === null) return (declared && table[declared + '.' + name]) || table[iface + '.' + name] || table['*.' + name];
    const own = declared && indexed[declared];
    const exact = indexed[iface];
    const any = indexed['*'];
    return (own && own[name]) || (exact && exact[name]) || (any && any[name]);
  };

  const emptyObj = Object.freeze(Object.create(null));
  const define = Object.defineProperty;
  const keyOf = name => name.startsWith('@@') ? Symbol[name.slice(2)] : name;
  const setLength = (fn, length) => define(fn, 'length', { configurable: true, value: length });
  const { has: reflectHas, get: reflectGet, getOwnPropertyDescriptor: reflectDescriptor, defineProperty: reflectDefine, deleteProperty: reflectDelete, ownKeys: reflectOwnKeys, getPrototypeOf: reflectPrototype } = Reflect;
  const hasOwn = (object, key) => reflectDescriptor(object, key) !== undefined;
  const typedArrayTag = Object.getOwnPropertyDescriptor(Object.getPrototypeOf(Int8Array.prototype), Symbol.toStringTag).get;
  // 分片内所有 Realm 共享的 WebIDL 成员实现表与运行时索引
  // - memberTables 在首次 initShapeTables 时按接口分桶建立，special 汇总所有有特殊 getter 的成员名供 stableValue 排除缓存
  // - R 指向当前在分片 OS 线程中执行的活动 Realm；任何跨 Realm 入口与异步回调必须经 withRealm 或 try/finally 恢复 R
  const getters = {};
  const setters = {};
  const methods = {};
  const constructors = {};
  let memberTables = null;
  let piInstalled = false;
  let R = null;
  const withRealm = (realm, fn, a, b, c) => {
    const prev = R;
    R = realm;
    try { return fn(a, b, c); } finally { R = prev; }
  };
  const getGetterCache = () => R.getterCache || (R.getterCache = new Map());
  const getOwnDescriptors = () => R.ownDescriptors || (R.ownDescriptors = Object.create(null));
  const getIteratorStates = () => R.iteratorStates || (R.iteratorStates = new WeakMap());
  const getIteratorProtos = () => R.iteratorProtos || (R.iteratorProtos = Object.create(null));
  const getAnimationCallbacks = () => R.animationCallbacks || (R.animationCallbacks = new Set());
  const native = (fn, name, sourceName) => {
    Object.defineProperty(fn, 'name', { configurable: true, value: name });
    R.host.markNative(fn, 'function ' + sourceName + '() {\n    [native code]\n}');
    return fn;
  };
  const nativeFunction = (name, fn, length) => R.host.makeRealmFn ? R.host.makeRealmFn(R.g, name, length !== undefined ? length : fn.length, name, fn) : native(fn, name, name);
  // remapName 将形状表中的 Closure 监听表占位名 closure_lm_0 重映射为本 VM 随机全局名 R.closureName
  const remapName = n => n === 'closure_lm_0' ? R.closureName : n;
  const locationFields = address => {
    const record = R.host.parseURL(address);
    return { href: record.href, origin: record.origin, protocol: record.protocol, host: record.host, hostname: record.hostname, port: record.port, pathname: record.pathname, search: record.search, hash: record.hash };
  };
  const canonicalOf = name => R.shape.ifaceAliases[name] || name;
  const hasInterface = name => Boolean(name && Object.prototype.hasOwnProperty.call(R.shape.interfaces.parents, canonicalOf(name)));
  const pending = () => new R.E.Promise(() => {});
  const domException = (message, name) => new (getCtor('DOMException'))(message, name);
  const errorClass = text => {
    const match = /^(\w+): ([\s\S]*)$/.exec(text || '');
    const kind = match && match[1];
    const type = kind && (R.E[kind] || (typeof R.g[kind] === 'function' ? R.g[kind] : null)) || R.E.TypeError;
    return [type, match ? match[2] : text];
  };
  const throwCaptured = text => {
    const [type, message] = errorClass(text);
    const match = /^(\w+): /.exec(text);
    if (type === getCtor('DOMException') || (match && /Error$/.test(match[1]) && typeof R.E[match[1]] !== 'function' && typeof R.g[match[1]] !== 'function')) {
      throw domException(message, match[1]);
    }
    throw new type(message);
  };
  const brandError = (iface, member) => {
    const error = new R.E.TypeError("'" + member + "' called on an object that does not implement interface " + iface + '.');
    return error;
  };
  const brandOf = (self, iface, member) => {
    const brand = R.host.brandCheck(self, iface);
    if (!brand) throw brandError(iface, member);
    return brand;
  };
  const resolveRef = path => {
    if (path.startsWith('top.')) return (R.topRealm || R.api).singleton(path.slice(4));
    return R.api.singleton(path.startsWith('frame.') ? path.slice(6) : path);
  };
  const decode = encoded => {
    switch (encoded.t) {
      case 'u': return undefined;
      case 'null': return null;
      case 's': case 'b': return encoded.v;
      case 'n': return typeof encoded.v === 'string' ? Number(encoded.v) : encoded.v;
      case 'bigint': return BigInt(encoded.v);
      case 'sym': return Symbol(encoded.v);
      case 'a': return R.E.Array.from(encoded.v, decode);
      case 'ref': return resolveRef(encoded.v);
      case 'f': return nativeFunction(encoded.v, noopFn, 0);
      case 'o': return hasInterface(encoded.k) || hasInterface(encoded.c) ? create(hasInterface(encoded.k) ? encoded.k : encoded.c) : plainObject(encoded.c);
      case 'throw': return throwCaptured(encoded.v);
      default: return undefined;
    }
  };
  const plainObject = tag => {
    if (tag === 'Array') return new R.E.Array();
    const object = new R.E.Object();
    if (tag && tag !== 'Object') define(object, Symbol.toStringTag, { configurable: true, value: tag });
    return object;
  };
  const defaultFor = (iface, name) => {
    for (let current = iface; current; current = R.shape.interfaces.parents[current]) {
      const values = R.shape.defaults[current];
      if (values && Object.prototype.hasOwnProperty.call(values, name)) return values[name];
    }
    return undefined;
  };
  const coerceLike = (encoded, value) => {
    if (!encoded) return value;
    if (encoded.t === 's') return value === null ? '' : String(value);
    if (encoded.t === 'n') return Number(value);
    if (encoded.t === 'b') return Boolean(value);
    return value;
  };
  // readValue 按四级顺序解析实例属性：
  // 1. 写入覆盖值与指纹覆盖值（brand.over）
  // 2. 实例缓存值（brand.cache：对象、数组、函数及 stableValue 判定的稳定值）
  // 3. 宿主特殊 getter，按声明接口 -> 实例接口 -> 通配 '*' 顺序查找
  // 4. 实例取值表 brand.values（同步映射 closureName <-> closure_lm_0），缺失时沿父接口查 shape.defaults
  // 依据见 aistudio/waa/waa.md「4. Firefox 宿主与键顺序 / 实例取值」
  const readValue = (self, brand, name, declared) => {
    const over = brand.over;
    const ov = over[name];
    if (ov !== undefined || name in over) return ov;
    const cache = brand.cache;
    if (cache !== null) {
      const cached = cache.get(name);
      if (cached !== undefined) return cached;
    }
    const special = lookupMember(getters, memberTables && memberTables.getters, declared, brand.iface, name);
    if (special) return special.call(self, brand);
    const vKey = (R.closureName !== 'closure_lm_0' && (name === R.closureName || name === 'closure_lm_0')) ? (name === R.closureName ? 'closure_lm_0' : '') : name;
    const encoded = (vKey !== '' && Object.prototype.hasOwnProperty.call(brand.values, vKey)) ? brand.values[vKey] : defaultFor(brand.iface, name);
    if (encoded === undefined) {
      return undefined;
    }
    const value = decode(encoded);
    if (encoded.t === 'o' || encoded.t === 'a' || encoded.t === 'f' || stableValue(encoded, name, value)) {
      (brand.cache || (brand.cache = new R.E.Map())).set(name, value);
    }
    return value;
  };
  // stableValue 判断解码出的原始值或单例在后续读取中恒定，可写入 brand.cache 复用
  // 约束：任意接口注册了同名特殊 getter 的成员不缓存；document 创建前取得的 document.* 单例由 stableSingleton 排除
  const stableValue = (encoded, name, value) => {
    if (value === undefined || memberTables === null || name in memberTables.special) return false;
    switch (encoded.t) {
      case 's': case 'b': case 'n': case 'null': case 'bigint': return true;
      case 'ref':
        if (encoded.v.startsWith('top.')) return (R.topRealm || R.api).stableSingleton(encoded.v.slice(4));
        return R.api.stableSingleton(encoded.v.startsWith('frame.') ? encoded.v.slice(6) : encoded.v);
      default: return false;
    }
  };
  const read = (self, brand, name, declared) => readValue(self, brand, name, declared);
  const write = (self, brand, name, value, declared) => {
    const special = (declared && setters[declared + '.' + name]) || setters[brand.iface + '.' + name] || setters['*.' + name];
    if (special) return special.call(self, brand, value);
    if (/^on[a-z]+$/.test(name) && !brand.owner) return setEventHandler(brand, name, value);
    const vKey = (R.closureName !== 'closure_lm_0' && (name === R.closureName || name === 'closure_lm_0')) ? (name === R.closureName ? 'closure_lm_0' : '') : name;
    const encoded = (vKey !== '' && Object.prototype.hasOwnProperty.call(brand.values, vKey)) ? brand.values[vKey] : defaultFor(brand.iface, name);
    brand.over[name] = coerceLike(encoded, value);
    if (brand.cache !== null) brand.cache.delete(name);
    if (brand.owner) (brand.owner.attrs || (brand.owner.attrs = new R.E.Map())).set('style', inlineStyle(brand));
  };
  const invoke = (self, brand, iface, name, args) => {
    const implementation = lookupMember(methods, memberTables && memberTables.methods, null, iface, name);
    const result = implementation ? implementation.call(self, brand, args) : undefined;
    return result;
  };
  // toRealmError 将共享锚点 Realm 同步抛出的原生错误按 name/message 重建到当前目标 Realm，其余异常原样返回
  const toRealmError = error => {
    if (!(error instanceof Error)) return error;
    const name = typeof error.name === 'string' && error.name ? error.name : 'Error';
    const Ctor = (name === 'Error' || name === 'InternalError' || nativeErrorNames.has(name)) ? (R.E[name] || R.E.Error) : R.E.Error;
    const rebuilt = new Ctor(typeof error.message === 'string' ? error.message : '');
    if (Ctor === R.E.Error && name !== 'Error') rebuilt.name = name;
    return rebuilt;
  };
  // WebIDL C++ 跳板统一回调表，本 Realm 所有原型与成员共用以下 7 个函数，顺序与 realm.webidlDispatch 槽位 0..6 及 mozjs.cpp 严格绑定：
  // [0] dispatchGet  [1] dispatchSet  [2] dispatchMethod  [3] dispatchStaticGet
  // [4] dispatchStaticMethod  [5] dispatchCtor  [6] dispatchDecode
  // 约束：this 为 null/undefined 时绑定为 R.g
  // isPromise 为真时品牌检查失败、参数不足或同步抛错返回本 Realm rejected Promise，无实现时返回永不完成的 Promise
  // 依据见 aistudio/waa/waa.md「4. Firefox 宿主与键顺序 / 接口对象与品牌检查」
  const dispatchGet = (rawThis, iface, name, getterName, isPromise) => {
    const self = rawThis == null ? R.g : rawThis;
    if (isPromise) {
      const brand = R.host.brandCheck(self, iface);
      if (!brand) return R.E.Promise.reject(brandError(iface, getterName));
      try {
        const value = read(self, brand, name, iface);
        return R.host.kindOf(value) === 'Promise' ? value : pending();
      } catch (caught) {
        return R.E.Promise.reject(toRealmError(caught));
      }
    }
    return read(self, brandOf(self, iface, getterName), name, iface);
  };
  const dispatchSet = (rawThis, value, iface, name, setterName) => {
    const self = rawThis == null ? R.g : rawThis;
    write(self, brandOf(self, iface, setterName), name, value, iface);
  };
  const arityFail = (iface, member, required, isOverloaded, argc) => {
    if (argc >= required) return null;
    if (isOverloaded) return new R.E.TypeError(iface + '.' + member + ': ' + argc + ' is not a valid argument count for any overload.');
    return new R.E.TypeError(iface + '.' + member + ': At least ' + required + (required === 1 ? ' argument' : ' arguments') + ' required, but only ' + argc + ' passed');
  };
  const dispatchMethod = (rawThis, iface, member, isPromise, required, isOverloaded, args) => {
    const self = rawThis == null ? R.g : rawThis;
    if (isPromise) {
      const brand = R.host.brandCheck(self, iface);
      if (!brand) return R.E.Promise.reject(brandError(iface, member));
      const error = arityFail(iface, member, required, isOverloaded, args.length);
      if (error) return R.E.Promise.reject(error);
      try {
        const value = invoke(self, brand, iface, member, args);
        return value === undefined ? pending() : value;
      } catch (caught) {
        return R.E.Promise.reject(toRealmError(caught));
      }
    }
    const brand = brandOf(self, iface, member);
    const error = arityFail(iface, member, required, isOverloaded, args.length);
    if (error) throw error;
    return invoke(self, brand, iface, member, args);
  };
  const dispatchStaticGet = (iface, name) => {
    const implementation = getters[iface + '.' + name + ':static'];
    return implementation ? implementation() : undefined;
  };
  const dispatchStaticMethod = (rawThis, iface, member, required, isOverloaded, args) => {
    const error = arityFail(iface, member, required, isOverloaded, args.length);
    if (error) throw error;
    const implementation = methods[iface + '.' + member + ':static'];
    return implementation ? implementation.call(rawThis, null, args) : undefined;
  };
  const dispatchCtor = (name, isConstructing, callBehavior, constructBehavior, args) => {
    if (!isConstructing && callBehavior !== 'ok') return throwCaptured(callBehavior);
    const implementation = constructors[name];
    if (implementation) return implementation(args);
    if (R.host.isA(name, 'Event') && /At least 1 argument required/.test(constructBehavior)) {
      if (args.length < 1) return throwCaptured(constructBehavior);
      return eventInit(create(name), args[0], args[1]);
    }
    if (constructBehavior.startsWith('ok')) return create(name);
    const required = /At least (\d+) arguments? required/.exec(constructBehavior);
    if (required && args.length >= Number(required[1])) return create(name);
    return throwCaptured(constructBehavior);
  };
  const dispatchDecode = (iface, name) => {
    for (const entry of R.shape.members(iface)) {
      if (entry.n === name) return entry.v.t === 'ref' || entry.v.t === 'o' ? undefined : decode(entry.v);
    }
    return undefined;
  };
  const makeGetter = (iface, entry) => {
    const cacheKey = 'g:' + iface + ':' + entry.n;
    if (getGetterCache().has(cacheKey)) return getGetterCache().get(cacheKey);
    const name = entry.n;
    const promise = R.shape.promiseSet.has(iface + '.' + name + ':get');
    const getter = R.host.makeWebIDLGetter(R.g, iface, name, entry.g, entry.gl || 0, promise, false, R.webidlDispatch[0]);
    getGetterCache().set(cacheKey, getter);
    return getter;
  };
  const makeSetter = (iface, entry) => {
    const cacheKey = 's:' + iface + ':' + entry.n;
    if (getGetterCache().has(cacheKey)) return getGetterCache().get(cacheKey);
    const name = entry.n;
    const setter = R.host.makeWebIDLSetter(R.g, iface, name, entry.s, entry.sl === undefined ? 1 : entry.sl, R.webidlDispatch[1]);
    getGetterCache().set(cacheKey, setter);
    return setter;
  };
  const makeStaticGetter = (iface, entry) => R.host.makeWebIDLGetter(R.g, iface, entry.n, entry.g, entry.gl || 0, false, true, R.webidlDispatch[3]);
  const makeStatic = (iface, entry) => {
    const member = entry.n;
    const required = entry.nat === false ? 0 : entry.l || 0;
    return R.host.makeWebIDLMethod(R.g, iface, member, entry.fn || member, entry.l || 0, required, false, overloaded.has(iface + '.' + member), true, R.webidlDispatch[4]);
  };
  // makeMethod 创建 WebIDL 原型方法；@@iterator 按 Firefox 约定在 fn 为 values 时复用 Array.prototype.values，
  // fn 为 entries 时与同名 entries 方法共享同一函数引用
  const makeMethod = (iface, entry) => {
    const name = entry.n;
    if (name === '@@iterator' && entry.fn === 'values') return R.E.ArrayProtoValues;
    if (name === '@@iterator' && entry.fn === 'entries') return makeMethod(iface, { n: 'entries', f: entry.f, k: 'm', l: 0, fn: 'entries', nat: true });
    const cacheKey = 'm:' + iface + ':' + name;
    if (name === 'entries' && getGetterCache().has(cacheKey)) return getGetterCache().get(cacheKey);
    const key = keyOf(name);
    const member = typeof key === 'symbol' ? entry.fn : name;
    const promise = R.shape.promiseSet.has(iface + '.' + name);
    const required = entry.nat === false ? 0 : entry.l || 0;
    const method = R.host.makeWebIDLMethod(R.g, iface, member, entry.fn || member, entry.l || 0, required, promise, overloaded.has(iface + '.' + member), false, R.webidlDispatch[2]);
    if (name === 'entries') getGetterCache().set(cacheKey, method);
    return method;
  };
  // memberInstallable 与 installable 过滤形状表成员条目：跳过采集失败的 err 项与顶层占位 slot 项，k === 'i' 仅允许定义 constructor
  const memberInstallable = (name, kind) => keyOf(name) !== undefined && (kind === 'v' || kind === 'm' || kind === 'a' || (kind === 'i' && name === 'constructor'));
  const installable = entry => !entry.err && memberInstallable(entry.n, entry.k);
  const entryDescriptor = (target, iface, entry, ctor) => {
    const flags = entry.f || '';
    const configurable = has(flags, 'c'), enumerable = has(flags, 'e'), writable = has(flags, 'w');
    if (entry.k === 'i') return { configurable, enumerable, writable, value: ctor };
    if (entry.k === 'v') return { configurable, enumerable, writable, value: entry.v.t === 'ref' || entry.v.t === 'o' ? undefined : decode(entry.v) };
    if (entry.k === 'm') return { configurable, enumerable, writable, value: ctor && target === ctor ? makeStatic(iface, entry) : makeMethod(iface, entry) };
    return { configurable, enumerable, get: entry.g ? (ctor && target === ctor ? makeStaticGetter(iface, entry) : makeGetter(iface, entry)) : undefined, set: entry.s ? makeSetter(iface, entry) : undefined };
  };
  const installEntry = (target, iface, entry, ctor) => {
    if (installable(entry)) define(target, keyOf(entry.n), entryDescriptor(target, iface, entry, ctor));
  };
  // ensureProtoSpec 向 C++ 进程级表注册接口原型规格，并在分片共享的 protoSymbols 中缓存建原型时须立即定义的 @@ 符号条目
  // 其余字符串成员由 C++ LazyProtoClass 在首次访问或枚举时按形状表顺序惰性物化；依据见 aistudio/waa/waa.md「4. Firefox 宿主与键顺序」
  const ensureProtoSpec = iface => {
    if (!R.host.hasProtoSpec(iface)) {
      R.host.registerProtoSpec(iface, R.shape.members(iface), R.shape.promiseObj, overloadedObj);
    }
    let syms = R.shape.protoSymbols[iface];
    if (syms === undefined) {
      syms = [];
      for (const entry of R.shape.members(iface)) {
        if (!entry.err && entry.n.startsWith('@@') && memberInstallable(entry.n, entry.k)) syms.push(entry);
      }
      R.shape.protoSymbols[iface] = syms;
    }
    return syms;
  };
  // ownFor 沿本接口及最近非 ES 祖先查找 shape.own 并按 Realm 缓存描述符；数组与函数值每次实例化重新解码，其余复用同一描述符
  const ownFor = canonical => {
    let cached = getOwnDescriptors()[canonical];
    if (cached !== undefined) return cached;
    let own = R.shape.own[canonical];
    for (let current = R.shape.interfaces.parents[canonical]; !own && current && !ES.has(current); current = R.shape.interfaces.parents[current]) own = R.shape.own[current];
    if (!own) return (getOwnDescriptors()[canonical] = null);
    const list = [];
    for (let i = 0; i < own.length; i++) {
      const entry = own[i];
      if (!installable(entry)) continue;
      const key = keyOf(remapName(entry.n));
      if (entry.k === 'v' && entry.v && (entry.v.t === 'a' || entry.v.t === 'f')) {
        list.push({ key, entry, desc: null });
      } else {
        list.push({ key, entry: null, desc: entryDescriptor(null, canonical, entry, null) });
      }
    }
    return (getOwnDescriptors()[canonical] = list.length ? list : null);
  };
  // create 创建带品牌记录的 WebIDL 实例并安装 own 属性；Storage 返回命名属性 Proxy 且由 storageProxy 将品牌绑定到 proxy
  const create = (iface, values) => {
    const canonical = canonicalOf(iface);
    const proto = getProto(canonical) || R.E.Object.prototype;
    const object = R.E.Object.create(proto);
    const brand = { iface: canonical, values: values || R.shape.defaults[canonical] || {}, over: Object.create(null), cache: null, children: null, parent: null, attrs: null, listeners: null, realm: R.api };
    if (brand.iface === 'Storage') return storageProxy(object, brand);
    R.brands.set(object, brand);
    const own = ownFor(canonical);
    if (own !== null) {
      for (let i = 0; i < own.length; i++) {
        const item = own[i];
        define(object, item.key, item.desc !== null ? item.desc : entryDescriptor(object, canonical, item.entry, null));
      }
    }
    return object;
  };
  const makeConstructor = (info, proto) => R.host.makeWebIDLCtor(R.g, info.cn, info.l || 0, proto, Boolean(info.pw), info.call || 'TypeError: Illegal constructor.', info.construct || 'TypeError: Illegal constructor.', R.webidlDispatch[5]);
  const getInfo = name => {
    const canonical = canonicalOf(name);
    if (!Object.prototype.hasOwnProperty.call(R.shape.interfaces.parents, canonical)) return undefined;
    return R.shape.iface(canonical);
  };
  // ensureInterface 按父接口优先惰性创建 WebIDL 构造器与原型：ES 内建类直用引擎实现，其余由 C++ LazyProtoClass 建原型
  // 建原型时仅安装构造器静态成员 st 与原型 @@ 符号成员（@@iterator 为 entries 时复用 proto.entries）
  // 依据见 aistudio/waa/waa.md「4. Firefox 宿主与键顺序 / 接口对象与品牌检查」
  const ensureInterface = name => {
    const canonical = canonicalOf(name);
    if (R.ctors[canonical]) return true;
    if (!Object.prototype.hasOwnProperty.call(R.shape.interfaces.parents, canonical)) return false;
    if (ES.has(canonical)) {
      const ctor = R.E[canonical] || R.g[canonical];
      if (typeof ctor === 'function') {
        R.ctors[canonical] = ctor;
        R.protos[canonical] = ctor.prototype;
        return true;
      }
    }
    const info = getInfo(canonical);
    if (!info) return false;
    const protoParent = info.pp && ensureInterface(info.pp) ? R.protos[canonicalOf(info.pp)] : R.E.Object.prototype;
    const syms = ensureProtoSpec(info.cn);
    const proto = R.host.newLazyProto(R.g, protoParent, info.cn, R.webidlDispatch, undefined);
    const ctor = makeConstructor(info, proto);
    R.host.setLazyProtoCtor(proto, ctor);
    if (info.p && ensureInterface(info.p) && R.ctors[canonicalOf(info.p)]) Object.setPrototypeOf(ctor, R.ctors[canonicalOf(info.p)]);
    R.ctors[canonical] = ctor;
    R.protos[canonical] = proto;
    for (const entry of info.st) installEntry(ctor, info.cn, entry, ctor);
    for (const entry of syms) {
      if (entry.n === '@@iterator' && entry.fn === 'entries') {
        const flags = entry.f || '';
        const fn = proto.entries;
        define(proto, Symbol.iterator, { configurable: has(flags, 'c'), enumerable: has(flags, 'e'), writable: has(flags, 'w'), value: fn });
      } else {
        installEntry(proto, info.cn, entry, ctor);
      }
    }
    return true;
  };
  const getCtor = name => {
    const canonical = canonicalOf(name);
    if (!R.ctors[canonical]) ensureInterface(canonical);
    return R.ctors[canonical];
  };
  const getProto = name => {
    const canonical = canonicalOf(name);
    if (!R.protos[canonical]) ensureInterface(canonical);
    return R.protos[canonical];
  };
  const buildGlobal = (entry, previous) => {
    const name = remapName(entry.n);
    const flags = entry.f || '';
    if (entry.k === 'i') {
      const value = getCtor(name) || (previous && previous.value);
      return value !== undefined ? { configurable: has(flags, 'c'), enumerable: has(flags, 'e'), writable: has(flags, 'w'), value } : null;
    }
    if (entry.k === 'm') {
      let value = previous && 'value' in previous ? previous.value : undefined;
      if (value === undefined) value = R.hostGlobals[name] ? nativeFunction(entry.fn || name, R.hostGlobals[name]) : makeMethod('Window', entry);
      return { configurable: has(flags, 'c'), enumerable: has(flags, 'e'), writable: has(flags, 'w'), value };
    }
    if (entry.k === 'a') {
      return { configurable: has(flags, 'c'), enumerable: has(flags, 'e'), get: entry.g ? makeGetter('Window', entry) : undefined, set: entry.s ? makeSetter('Window', entry) : undefined };
    }
    if (entry.k === 'v') {
      let value = previous && 'value' in previous ? previous.value : undefined;
      if (Object.prototype.hasOwnProperty.call((R.profile.globals || emptyObj), name)) value = Array.isArray((R.profile.globals || emptyObj)[name]) ? R.E.Array.from((R.profile.globals || emptyObj)[name]) : (R.profile.globals || emptyObj)[name];
      else if (value === undefined && name !== 'undefined') {
        const namespace = R.shape.namespaces[name];
        value = namespace ? namespaceObject(name, namespace) : entry.v.t === 'o' ? plainObject(entry.v.c) : entry.v.t === 'ref' ? undefined : decode(entry.v);
      }
      return { configurable: has(flags, 'c'), enumerable: has(flags, 'e'), writable: has(flags, 'w'), value };
    }
    return null;
  };
  function namespaceObject(name, namespace) {
    const object = new R.E.Object();
    for (const entry of namespace.own) {
      if (entry.n === '@@toStringTag') { define(object, Symbol.toStringTag, { configurable: true, value: entry.v.v }); continue; }
      if (entry.k === 'm') {
        const nsName = name + '.' + entry.n;
        const realm = R;
        const method = nativeFunction(entry.fn || entry.n, function (...args) {
          const prev = R; R = realm;
          try {
            const implementation = methods[nsName];
            if (implementation) return implementation.call(this, null, args);
            return undefined;
          } finally { R = prev; }
        }, entry.l || 0);
        define(object, entry.n, { configurable: has(entry.f, 'c'), enumerable: has(entry.f, 'e'), writable: has(entry.f, 'w'), value: method });
      } else if (entry.k === 'v') {
        define(object, entry.n, { configurable: has(entry.f, 'c'), enumerable: has(entry.f, 'e'), writable: has(entry.f, 'w'), value: entry.v.t === 'o' ? plainObject(entry.v.c) : decode(entry.v) });
      }
    }
    return object;
  }
  const childrenOf = brand => brand.children || (brand.children = []);
  const brandFor = node => R.brands.get(node);
  const isElement = node => { const brand = brandFor(node); return Boolean(brand) && R.host.isA(brand.iface, 'Element'); };
  const connected = node => {
    for (let current = node; current; ) {
      const brand = brandFor(current);
      if (!brand) return false;
      if (R.host.isA(brand.iface, 'Document')) return true;
      current = brand.parent;
    }
    return false;
  };
  // detach 断开节点与父节点关系；若已连接子树含 iframe，则将其 contentWindow 置为 closed 并经 setNonLive 解除活跃，同时重排父窗口数字帧下标
  const detach = node => {
    const brand = brandFor(node);
    if (!brand || !brand.parent) return;
    const wasConnected = connected(node);
    const parentChildren = childrenOf(brandFor(brand.parent));
    const index = parentChildren.indexOf(node);
    if (index >= 0) parentChildren.splice(index, 1);
    brand.parent = null;
    if (!wasConnected) return;
    const discard = current => {
      const frame = brandFor(current);
      if (frame.iface !== 'HTMLIFrameElement' || !frame.contentWindow) return;
      const deadWin = frame.contentWindow;
      Object.assign(brandFor(deadWin).over, { closed: true, parent: null, top: null, frameElement: null });
      frame.contentWindow = null;
      if (R.host.setNonLive) R.host.setNonLive(deadWin);
    };
    discard(node);
    walk(node, discard);
    syncFrames();
  };
  const syncFrames = () => {
    for (const name of Object.getOwnPropertyNames(R.g)) if (/^\d+$/.test(name)) delete R.g[name];
    const document = R.singletons.document;
    if (!document) return;
    let index = 0;
    walk(document, node => {
      const brand = brandFor(node);
      if (brand.iface === 'HTMLIFrameElement' && brand.contentWindow) define(R.g, String(index++), { configurable: true, enumerable: true, writable: false, value: brand.contentWindow });
    });
  };
  const insert = (parent, node, before) => {
    const parentBrand = brandFor(parent);
    const nodeBrand = brandFor(node);
    if (!nodeBrand) throw new R.E.TypeError("Node.appendChild: Argument 1 does not implement interface Node.");
    if (R.host.isA(nodeBrand.iface, 'DocumentFragment')) {
      for (const child of childrenOf(nodeBrand).slice()) insert(parent, child, before);
      return node;
    }
    detach(node);
    const list = childrenOf(parentBrand);
    const index = before ? list.indexOf(before) : -1;
    if (index >= 0) list.splice(index, 0, node); else list.push(node);
    nodeBrand.parent = parent;
    if (connected(node)) attached(node);
    return node;
  };
  // attached 在节点挂入文档后为未初始化 iframe 建立独立 Realm 并重排数字帧下标
  // 导航与 about:blank load 规则见 aistudio/waa/waa.md「3. 解释器、VM 与 Realm / Realm」
  const attached = node => {
    const brand = brandFor(node);
    if (brand.iface === 'HTMLIFrameElement' && !brand.contentWindow && R.host.createIframeWindow) {
      brand.contentWindow = R.host.createIframeWindow();
      syncFrames();
      const rawSrc = attribute(brand, 'src');
      const address = rawSrc ? resolveURL(rawSrc, brand.document) : '';
      if (/^https?:/i.test(address)) {
        if (R.host.loadFrame) navigateFrame(node, brand, address);
        else { const realm = R; R.host.queueTask(0, () => withRealm(realm, frameLoaded, node)); }
      } else {
        frameLoaded(node);
      }
    }
    for (const child of childrenOf(brand)) attached(child);
  };
  const frameLoaded = node => { const event = create('Event', undefined); brandFor(event).over.isTrusted = true; dispatch(node, event, 'load'); };
  // navigateFrame 经宿主网络载入 iframe 地址，响应到达后提交文档地址并派发可信 load；期间若 iframe 已移除则忽略
  // 依据见 aistudio/waa/waa.md「3. 解释器、VM 与 Realm / Realm」
  const navigateFrame = (node, brand, address) => {
    const realm = R;
    const view = brand.contentWindow;
    R.host.loadFrame(address, loaded => {
      const prev = R; R = realm;
      try {
        if (brand.contentWindow !== view) return;
        if (loaded) brandFor(view).navigate(address);
        frameLoaded(node);
      } finally { R = prev; }
    });
  };
  const tagName = brand => (brand.tag || '').toUpperCase();
  const walk = (root, visit) => {
    for (const child of childrenOf(brandFor(root))) {
      if (visit(child) === true) return true;
      if (walk(child, visit) === true) return true;
    }
    return false;
  };
  // parseSelector 验证并解析整个选择器列表，语法错误抛与 Firefox 一致的 SyntaxError DOMException
  const parseSelector = (selector, caller) => {
    const fail = () => { throw domException(caller + ": '" + selector + "' is not a valid selector", 'SyntaxError'); };
    const trimmed = trimCSSSpace(selector);
    if (!trimmed) fail();
    if (isSimpleTag(trimmed)) return { simpleTag: asciiLower(trimmed) };
    const rawParts = [];
    let start = 0;
    let depthParen = 0;
    let depthBracket = 0;
    let quote = 0;
    for (let i = 0; i < trimmed.length; i++) {
      const c = trimmed.charCodeAt(i);
      if (quote) {
        if (c === 92) { i++; continue; }
        if (c === quote) quote = 0;
        continue;
      }
      if (c === 34 || c === 39) { quote = c; continue; }
      if (c === 92) { i++; continue; }
      if ((c < 32 && !isCSSSpace(c)) || c === 127) fail();
      if (c === 40) depthParen++;
      else if (c === 41) { if (depthParen === 0) fail(); depthParen--; }
      else if (c === 91) depthBracket++;
      else if (c === 93) { if (depthBracket === 0) fail(); depthBracket--; }
      else if (c === 44 && depthParen === 0 && depthBracket === 0) {
        rawParts.push(trimmed.slice(start, i));
        start = i + 1;
      }
    }
    rawParts.push(trimmed.slice(start));
    const parts = new Array(rawParts.length);
    for (let i = 0; i < rawParts.length; i++) {
      const text = trimCSSSpace(rawParts[i]);
      if (!text) fail();
      const match = /^([a-zA-Z][\w-]*|\*)?(?:#([\w-]+))?((?:\.[\w-]+)*)$/.exec(text);
      parts[i] = match
        ? {
            tag: match[1] && match[1] !== '*' ? asciiLower(match[1]) : '',
            id: match[2] || '',
            classes: match[3] ? match[3].slice(1).split('.') : null,
          }
        : null;
    }
    return { parts };
  };
  const matchesParsedSelector = (node, parsed) => {
    const brand = brandFor(node);
    if (!brand || !R.host.isA(brand.iface, 'Element')) return false;
    if (parsed.simpleTag !== undefined) return parsed.simpleTag === (brand.tag || '');
    const parts = parsed.parts;
    let classes = null;
    for (let i = 0; i < parts.length; i++) {
      const part = parts[i];
      if (!part) continue;
      if (part.tag && part.tag !== (brand.tag || '')) continue;
      if (part.id && attribute(brand, 'id') !== part.id) continue;
      if (part.classes) {
        if (classes === null) classes = String(attribute(brand, 'class') || '').split(/[ \t\n\r\f]+/);
        let all = true;
        for (let j = 0; j < part.classes.length; j++) {
          if (!classes.includes(part.classes[j])) { all = false; break; }
        }
        if (!all) continue;
      }
      return true;
    }
    return false;
  };
  const queryFirst = (root, selector, caller) => {
    const parsed = parseSelector(String(selector), caller);
    let found = null;
    walk(root, node => { if (matchesParsedSelector(node, parsed)) { found = node; return true; } });
    return found;
  };
  const queryAll = (root, selector, caller) => {
    const parsed = parseSelector(String(selector), caller);
    const found = [];
    walk(root, node => { if (matchesParsedSelector(node, parsed)) found.push(node); });
    return collection('NodeList', found);
  };
  const attribute = (brand, name) => brand.attrs ? brand.attrs.get(name) ?? null : null;
  const inlineStyle = brand => Object.entries(brand.over).filter(([, value]) => value !== '').map(([name, value]) => name.replace(/[A-Z]/g, letter => '-' + letter.toLowerCase()) + ': ' + value + ';').join(' ');
  // documentFallbackBaseURI 返回文档忽略 <base> 时的基准地址：about:blank iframe 继承创建者文档的 baseURI，其余取完整文档地址
  const documentFallbackBaseURI = doc => {
    const ownerDoc = doc || R.api.singleton('document');
    const docBrand = ownerDoc ? brandFor(ownerDoc) : null;
    const docURL = docBrand ? String(readValue(ownerDoc, docBrand, 'URL') || '') : '';
    if (docURL && docURL !== 'about:blank') return docURL;
    if (R.topRealm) return R.topRealm.baseURI();
    return R.profile.location ? R.profile.location.href : 'about:blank';
  };
  // documentBaseURI 按 HTML 规范返回文档当前 baseURI：首个带 href 的 <base>、顶层初始 <base> 或文档回退地址
  // <base> 增删后即时生效；依据见 aistudio/waa/waa.md「4. Firefox 宿主与键顺序 / 接口对象与品牌检查」
  const documentBaseURI = doc => {
    const ownerDoc = doc || R.api.singleton('document');
    const fallback = documentFallbackBaseURI(ownerDoc);
    if (ownerDoc) {
      let baseHref = null;
      walk(ownerDoc, node => {
        const nodeBrand = brandFor(node);
        if (nodeBrand.tag === 'base' && nodeBrand.attrs && nodeBrand.attrs.has('href')) {
          baseHref = nodeBrand.attrs.get('href');
          return true;
        }
      });
      if (baseHref !== null) {
        const [record] = parseURLRecord(baseHref, fallback);
        if (record !== null) return record.href;
      }
    }
    if (R.realmName === 'top' && R.profile.baseURI) return R.profile.baseURI;
    return fallback;
  };
  const resolveURL = (value, doc) => {
    const [record] = parseURLRecord(String(value), documentBaseURI(doc));
    return record !== null ? record.href : String(value);
  };
  const collection = (iface, items) => {
    const object = create(iface);
    items.forEach((item, index) => define(object, index, { configurable: true, enumerable: true, value: item }));
    brandFor(object).items = items;
    return object;
  };
  const listenersOf = brand => brand.listeners || (brand.listeners = new R.E.Map());
  const listenerOptions = options => {
    if (options === null || typeof options !== 'object') return { capture: Boolean(options), once: false, passive: null, signal: null };
    const capture = Boolean(options.capture);
    const once = Boolean(options.once);
    const passive = options.passive === undefined ? null : Boolean(options.passive);
    const signal = options.signal;
    if (signal !== undefined && !R.host.brandCheck(signal, 'AbortSignal')) throw new R.E.TypeError("EventTarget.addEventListener: 'signal' member of AddEventListenerOptions does not implement interface AbortSignal.");
    return { capture, once, passive, signal: signal === undefined ? null : signal };
  };
  const captureOption = options => options === null || typeof options !== 'object' ? Boolean(options) : Boolean(options.capture);
  const defaultPassive = (target, type) => passiveTypes.has(type) && (target === R.g || target === R.api.singleton('document') || target === R.api.singleton('document.documentElement') || target === R.api.singleton('document.body'));
  const removeListener = (brand, type, entry) => {
    if (entry.removed) return;
    entry.removed = true;
    if (R.listenerCounts[type] > 0) R.listenerCounts[type]--;
    const list = listenersOf(brand).get(type);
    if (list) listenersOf(brand).set(type, list.filter(item => item !== entry));
  };
  const setEventHandler = (brand, name, value) => {
    const type = name.slice(2);
    const handler = value !== null && (typeof value === 'object' || typeof value === 'function') ? value : null;
    brand.over[name] = handler;
    const list = listenersOf(brand).get(type) || [];
    const entry = list.find(item => item.handler);
    if (handler === null) {
      if (entry) removeListener(brand, type, entry);
      return;
    }
    if (!entry) {
      listenersOf(brand).set(type, [...list, { handler: true, listener: null, capture: false, once: false, passive: false, removed: false }]);
      R.listenerCounts[type] = (R.listenerCounts[type] || 0) + 1;
    }
  };
  const cancelEvent = eventBrand => {
    if (readValue(null, eventBrand, 'cancelable') && !eventBrand.passive) eventBrand.over.defaultPrevented = true;
  };
  const callHandler = (node, event, eventBrand, name, checkpoint) => {
    const handler = brandFor(node).over['on' + name];
    if (typeof handler !== 'function') return;
    if (name === 'error' && node === R.g && R.host.isA(eventBrand.iface, 'ErrorEvent')) {
      const field = key => readValue(event, eventBrand, key);
      if (R.host.callListener(checkpoint, handler, node, field('message'), field('filename'), field('lineno'), field('colno'), field('error')) === true) cancelEvent(eventBrand);
      return;
    }
    if (R.host.callListener(checkpoint, handler, node, event) === false) cancelEvent(eventBrand);
  };
  // reportException 将未捕获异常封装为可信 ErrorEvent 派发至本 Realm window，R.reporting 阻止处理器抛错重入
  // window.onerror 按 HTML 规范传 5 参且返回 true 取消默认行为，其余 on<type> 返回 false 取消默认行为
  const reportException = error => {
    if (R.reporting) return;
    R.reporting = true;
    try {
      const isError = error !== null && typeof error === 'object' && Object.prototype.toString.call(error) === '[object Error]';
      let message;
      try {
        message = isError ? Error.prototype.toString.call(error) : 'uncaught exception: ' + String(error);
      } catch (e) {
        message = 'uncaught exception: ' + Object.prototype.toString.call(error);
      }
      const [thrownFile, thrownLine, thrownColumn] = R.host.throwLocation();
      const event = create('ErrorEvent');
      Object.assign(brandFor(event).over, {
        type: 'error', message, error,
        filename: isError && typeof error.fileName === 'string' ? error.fileName : thrownFile,
        lineno: isError && typeof error.lineNumber === 'number' ? error.lineNumber : thrownLine,
        colno: isError && typeof error.columnNumber === 'number' ? error.columnNumber : thrownColumn,
        isTrusted: true, bubbles: true, cancelable: true, timeStamp: R.host.performanceNow(),
      });
      dispatch(R.g, event);
    } finally {
      R.reporting = false;
    }
  };
  const reportRejection = (type, promise, reason) => {
    const event = create('PromiseRejectionEvent');
    Object.assign(brandFor(event).over, { type, promise, reason, isTrusted: true, bubbles: false, cancelable: type === 'unhandledrejection', timeStamp: R.host.performanceNow() });
    dispatch(R.g, event);
  };
  const eventPath = target => {
    const path = [target];
    const brand = brandFor(target);
    if (!brand || brand.iface === 'Window') return path;
    for (let current = brand.parent; current; current = brandFor(current).parent) path.push(current);
    if (path[path.length - 1] === R.singletons.document) path.push(R.g);
    return path;
  };
  const invokeListeners = (node, event, eventBrand, name, capture) => {
    const nodeBrand = brandFor(node);
    if (!nodeBrand || nodeBrand.listeners === null) return;
    const list = nodeBrand.listeners.get(name);
    if (list === undefined || list.length === 0) return;
    eventBrand.over.currentTarget = node;
    // 异常上报派发期间跳过逐监听器微任务检查点，见 aistudio/waa/waa.md「3. 解释器、VM 与 Realm / 事件循环」
    const checkpoint = !R.reporting;
    for (let i = 0; i < list.length; i++) {
      const entry = list[i];
      if (eventBrand.stopImmediate) break;
      if (entry.removed || entry.capture !== capture) continue;
      if (entry.once) removeListener(nodeBrand, name, entry);
      eventBrand.passive = entry.passive;
      try {
        const listener = entry.listener;
        if (entry.handler) callHandler(node, event, eventBrand, name, checkpoint);
        else if (typeof listener === 'function') R.host.callListener(checkpoint, listener, node, event);
        else if (listener !== null && typeof listener === 'object') {
          const handleEvent = listener.handleEvent;
          if (typeof handleEvent !== 'function') throw new R.E.TypeError("Property 'handleEvent' is not callable.");
          R.host.callListener(checkpoint, handleEvent, listener, event);
        }
      } catch (error) {
        reportException(error);
        if (checkpoint && R.host.microtaskCheckpoint) R.host.microtaskCheckpoint();
      }
      eventBrand.passive = false;
    }
  };
  // dispatch 按 DOM 三阶段派发事件并返回 !defaultPrevented，同 VM 共享的 R.listenerCounts[name] 为 0 时直接短路
  const dispatch = (target, event, type) => {
    const eventBrand = brandFor(event);
    if (type !== undefined) eventBrand.over.type = type;
    const name = String(readValue(event, eventBrand, 'type'));
    const bubbles = Boolean(readValue(event, eventBrand, 'bubbles'));
    eventBrand.over.target = target;
    eventBrand.stop = false;
    eventBrand.stopImmediate = false;
    if (!(R.listenerCounts[name] > 0)) {
      eventBrand.path = null;
      eventBrand.over.currentTarget = null;
      eventBrand.over.eventPhase = 0;
      return !eventBrand.over.defaultPrevented;
    }
    const path = eventPath(target);
    eventBrand.path = path;
    for (let index = path.length - 1; index > 0 && !eventBrand.stop; index--) {
      eventBrand.over.eventPhase = 1;
      invokeListeners(path[index], event, eventBrand, name, true);
    }
    eventBrand.over.eventPhase = 2;
    if (!eventBrand.stop) invokeListeners(target, event, eventBrand, name, true);
    if (!eventBrand.stop) invokeListeners(target, event, eventBrand, name, false);
    if (bubbles) {
      for (let index = 1; index < path.length && !eventBrand.stop; index++) {
        eventBrand.over.eventPhase = 3;
        invokeListeners(path[index], event, eventBrand, name, false);
      }
    }
    eventBrand.path = null;
    eventBrand.over.currentTarget = null;
    eventBrand.over.eventPhase = 0;
    return !eventBrand.over.defaultPrevented;
  };
  const abortSignal = (signal, reason) => {
    const brand = brandFor(signal);
    if (brand.over.aborted) return;
    brand.over.aborted = true;
    brand.over.reason = reason === undefined ? domException('The operation was aborted. ', 'AbortError') : reason;
    for (const algorithm of (brand.abortAlgorithms || []).splice(0)) algorithm();
    const event = create('Event');
    Object.assign(brandFor(event).over, { type: 'abort', isTrusted: true, timeStamp: R.host.performanceNow() });
    dispatch(signal, event);
  };
  const onAbort = (signal, algorithm) => {
    const brand = brandFor(signal);
    (brand.abortAlgorithms || (brand.abortAlgorithms = [])).push(algorithm);
  };
  const newSignal = () => {
    const signal = create('AbortSignal');
    Object.assign(brandFor(signal).over, { aborted: false, reason: undefined });
    return signal;
  };
  const dataCloneError = text => domException(text, 'DataCloneError');
  const ownDataValue = (object, key) => {
    const descriptor = Object.getOwnPropertyDescriptor(object, key);
    return descriptor && 'value' in descriptor ? descriptor.value : undefined;
  };
  const cloneProperties = (value, copy, memory) => {
    for (const key of Object.keys(value)) define(copy, key, { configurable: true, enumerable: true, writable: true, value: cloneValue(value[key], memory) });
    return copy;
  };
  // cloneValue 实现 Firefox 结构化克隆，memory 保存已克隆对象与 transferMemory 预先 detach 的 ArrayBuffer 以处理共享与循环引用
  const cloneValue = (value, memory) => {
    if (typeof value === 'symbol') throw dataCloneError('unsupported type for structured data');
    if (value === null || (typeof value !== 'object' && typeof value !== 'function')) return value;
    if (memory.has(value)) return memory.get(value);
    const brand = R.brands.get(value);
    if (brand) {
      if (!serializableInterfaces.has(brand.iface)) throw dataCloneError(brand.iface + ' object could not be cloned.');
      const copy = create(brand.iface, brand.values);
      Object.assign(brandFor(copy).over, brand.over);
      memory.set(value, copy);
      return copy;
    }
    const kind = R.host.kindOf(value);
    let copy;
    switch (kind) {
      case 'Boolean': copy = R.E.Object(Boolean.prototype.valueOf.call(value)); break;
      case 'Number': copy = R.E.Object(Number.prototype.valueOf.call(value)); break;
      case 'String': copy = R.E.Object(String.prototype.valueOf.call(value)); break;
      case 'BigInt': copy = R.E.Object(BigInt.prototype.valueOf.call(value)); break;
      case 'Date': copy = new R.E.Date(Date.prototype.getTime.call(value)); break;
      case 'RegExp': copy = new R.E.RegExp(value.source, value.flags); break;
      case 'ArrayBuffer': {
        copy = new R.E.ArrayBuffer(value.byteLength);
        new R.E.Uint8Array(copy).set(new R.E.Uint8Array(value));
        break;
      }
      case 'DataView': {
        const buffer = cloneValue(value.buffer, memory);
        copy = new R.E.DataView(buffer, value.byteOffset, value.byteLength);
        break;
      }
      case 'TypedArray': {
        const buffer = cloneValue(value.buffer, memory);
        const tag = value[Symbol.toStringTag];
        copy = new (R.E[tag] || R.g[tag])(buffer, value.byteOffset, value.length);
        break;
      }
      case 'Map': {
        const entries = [...Map.prototype.entries.call(value)];
        copy = new R.E.Map();
        memory.set(value, copy);
        for (const [key, item] of entries) copy.set(cloneValue(key, memory), cloneValue(item, memory));
        return copy;
      }
      case 'Set': {
        const items = [...Set.prototype.values.call(value)];
        copy = new R.E.Set();
        memory.set(value, copy);
        for (const item of items) copy.add(cloneValue(item, memory));
        return copy;
      }
      case 'Error': {
        const name = value.name;
        const message = ownDataValue(value, 'message');
        const errName = nativeErrorNames.has(name) ? name : 'Error';
        copy = new (R.E[errName] || R.g[errName])(message === undefined ? undefined : String(message));
        for (const key of ['fileName', 'lineNumber', 'columnNumber']) {
          const field = ownDataValue(value, key);
          if (field !== undefined) define(copy, key, { configurable: true, enumerable: false, writable: true, value: field });
        }
        break;
      }
      case 'Array':
        copy = new R.E.Array(value.length);
        memory.set(value, copy);
        return cloneProperties(value, copy, memory);
      case 'Object': case 'Math': case 'JSON': case 'Arguments':
        copy = new R.E.Object();
        memory.set(value, copy);
        return cloneProperties(value, copy, memory);
      case 'Function': case 'AsyncFunction': case 'GeneratorFunction': case 'AsyncGeneratorFunction':
        throw dataCloneError('Function object could not be cloned.');
      default:
        throw dataCloneError(kind + ' object could not be cloned.');
    }
    memory.set(value, copy);
    return copy;
  };
  const transferMemory = transfer => {
    const memory = new R.E.Map();
    for (const item of transfer) {
      if (R.host.kindOf(item) !== 'ArrayBuffer') throw dataCloneError('Transferable object could not be cloned.');
      if (R.host.bufferDetached(item)) throw dataCloneError('ArrayBuffer object could not be cloned.');
      const copy = new R.E.ArrayBuffer(item.byteLength);
      new R.E.Uint8Array(copy).set(new R.E.Uint8Array(item));
      R.host.transferBuffer(item, 0);
      memory.set(item, copy);
    }
    return memory;
  };
  const pageOrigin = () => R.profile.location ? R.profile.location.origin : (R.topRealm ? R.topRealm.pageOrigin() : '');
  // liveCollection 按 (owner, key) 缓存动态集合 Proxy，每次下标与枚举访问均切回创建者 Realm 重算当前 DOM 树
  const liveCollection = (owner, key, iface, compute) => {
    const ownerBrand = brandFor(owner);
    const cache = ownerBrand.live || (ownerBrand.live = new R.E.Map());
    if (cache.has(key)) return cache.get(key);
    const object = create(iface);
    const brand = brandFor(object);
    define(brand, 'items', { get: compute });
    const indexOf = property => typeof property === 'string' && /^(0|[1-9]\d*)$/.test(property) ? Number(property) : -1;
    const realm = R;
    const runCompute = () => { const prev = R; R = realm; try { return compute(); } finally { R = prev; } };
    const proxy = new R.E.Proxy(object, {
      get: (target, property, receiver) => { const index = indexOf(property); return index >= 0 ? runCompute()[index] : reflectGet(target, property, receiver); },
      has: (target, property) => { const index = indexOf(property); return index >= 0 ? index < runCompute().length : reflectHas(target, property); },
      ownKeys: target => [...runCompute().map((item, index) => String(index)), ...reflectOwnKeys(target)],
      getOwnPropertyDescriptor: (target, property) => {
        const index = indexOf(property);
        if (index < 0) return reflectDescriptor(target, property);
        const items = runCompute();
        return index < items.length ? { value: items[index], writable: false, enumerable: true, configurable: true } : undefined;
      },
    });
    R.brands.set(proxy, brand);
    cache.set(key, proxy);
    return proxy;
  };
  const cloneTree = (brand, deep) => {
    const clone = create(brand.iface, brand.values);
    const cloneBrand = brandFor(clone);
    Object.assign(cloneBrand, { tag: brand.tag, document: brand.document, attrs: brand.attrs ? new R.E.Map(brand.attrs) : null });
    for (const name of ['data', 'textContent', 'nodeValue', 'value', 'checked']) if (Object.prototype.hasOwnProperty.call(brand.over, name)) cloneBrand.over[name] = brand.over[name];
    if (deep) for (const child of childrenOf(brand)) insert(clone, cloneTree(brandFor(child), true), null);
    return clone;
  };
  const isCharacterData = brand => R.host.isA(brand.iface, 'CharacterData');
  const dataOf = brand => brand.over.data === undefined ? '' : String(brand.over.data);
  const textOf = brand => {
    if (isCharacterData(brand)) return dataOf(brand);
    let text = '';
    for (const child of childrenOf(brand)) {
      const childBrand = brandFor(child);
      if (childBrand.iface === 'Text' || childBrand.iface === 'CDATASection') text += dataOf(childBrand);
      else if (!isCharacterData(childBrand)) text += textOf(childBrand);
    }
    return text;
  };
  const setCharacterData = (brand, value) => Object.assign(brand.over, { data: value, nodeValue: value, textContent: value });
  const serializeChildren = brand => childrenOf(brand).map(child => serializeNode(child, brand)).join('');
  const serializeNode = (node, parentBrand) => {
    const brand = brandFor(node);
    if (R.host.isA(brand.iface, 'Element')) {
      const attributes = brand.attrs ? [...brand.attrs].map(([name, value]) => ' ' + name + '="' + escapeAttribute(String(value)) + '"').join('') : '';
      if (voidElements.has(brand.tag)) return '<' + brand.tag + attributes + '>';
      return '<' + brand.tag + attributes + '>' + serializeChildren(brand) + '</' + brand.tag + '>';
    }
    if (brand.iface === 'Text' || brand.iface === 'CDATASection') return parentBrand && rawTextElements.has(parentBrand.tag) ? dataOf(brand) : escapeText(dataOf(brand));
    if (brand.iface === 'Comment') return '<!--' + dataOf(brand) + '-->';
    if (brand.iface === 'DocumentType') return '<!DOCTYPE html>';
    return '';
  };
  const bytesOf = value => {
    const kind = R.host.kindOf(value);
    if (kind === 'ArrayBuffer') return new R.E.Uint8Array(value).slice();
    if (kind === 'TypedArray' || kind === 'DataView') return new R.E.Uint8Array(value.buffer, value.byteOffset, value.byteLength).slice();
    return null;
  };
  const utf8Encode = text => {
    const bytes = [];
    for (let index = 0; index < text.length; index++) {
      let code = text.charCodeAt(index);
      if (code >= 0xd800 && code <= 0xdbff && index + 1 < text.length && (text.charCodeAt(index + 1) & 0xfc00) === 0xdc00) code = 0x10000 + ((code - 0xd800) << 10) + (text.charCodeAt(++index) - 0xdc00);
      else if (code >= 0xd800 && code <= 0xdfff) code = 0xfffd;
      if (code < 0x80) bytes.push(code);
      else if (code < 0x800) bytes.push(0xc0 | (code >> 6), 0x80 | (code & 63));
      else if (code < 0x10000) bytes.push(0xe0 | (code >> 12), 0x80 | ((code >> 6) & 63), 0x80 | (code & 63));
      else bytes.push(0xf0 | (code >> 18), 0x80 | ((code >> 12) & 63), 0x80 | ((code >> 6) & 63), 0x80 | (code & 63));
    }
    return new R.E.Uint8Array(bytes);
  };
  // utf8Decode 按 WHATWG UTF-8 解码器把字节解码为字符串，stream 为真时把末尾不完整的序列留在 state.pending
  const utf8Decode = (bytes, state, stream, fatal) => {
    const input = [...state.pending, ...bytes];
    state.pending = [];
    let output = '';
    let needed = 0, seen = 0, code = 0, lower = 0x80, upper = 0xbf, start = 0;
    const fail = () => { if (fatal) throw new R.E.TypeError('TextDecoder.decode: Decoding failed.'); output += '\ufffd'; };
    for (let index = 0; index < input.length; index++) {
      const byte = input[index];
      if (needed === 0) {
        start = index;
        if (byte <= 0x7f) { output += String.fromCharCode(byte); continue; }
        if (byte >= 0xc2 && byte <= 0xdf) { needed = 1; code = byte & 0x1f; }
        else if (byte >= 0xe0 && byte <= 0xef) { if (byte === 0xe0) lower = 0xa0; if (byte === 0xed) upper = 0x9f; needed = 2; code = byte & 0xf; }
        else if (byte >= 0xf0 && byte <= 0xf4) { if (byte === 0xf0) lower = 0x90; if (byte === 0xf4) upper = 0x8f; needed = 3; code = byte & 0x7; }
        else fail();
        continue;
      }
      if (byte < lower || byte > upper) {
        needed = seen = code = 0; lower = 0x80; upper = 0xbf;
        fail();
        index--;
        continue;
      }
      lower = 0x80; upper = 0xbf;
      code = (code << 6) | (byte & 0x3f);
      if (++seen !== needed) continue;
      output += String.fromCodePoint(code);
      needed = seen = code = 0;
    }
    if (needed !== 0) {
      if (stream) state.pending = input.slice(start);
      else fail();
    }
    return output;
  };
  const bodyText = bytes => utf8Decode(bytes, { pending: [] }, false, false);
  const blobFromParts = (iface, parts, type) => {
    const chunks = [];
    for (const part of parts) {
      const raw = bytesOf(part);
      if (raw) chunks.push(raw);
      else if (part !== null && typeof part === 'object' && brandFor(part) && brandFor(part).bytes) chunks.push(brandFor(part).bytes);
      else chunks.push(utf8Encode(String(part)));
    }
    const bytes = new R.E.Uint8Array(chunks.reduce((sum, chunk) => sum + chunk.length, 0));
    let offset = 0;
    for (const chunk of chunks) { bytes.set(chunk, offset); offset += chunk.length; }
    const blob = create(iface);
    brandFor(blob).bytes = bytes;
    Object.assign(brandFor(blob).over, { size: bytes.length, type: blobType(type) });
    return blob;
  };
  const blobParts = (iface, parts) => {
    if (parts === undefined) return [];
    if (parts === null || typeof parts !== 'object' || typeof parts[Symbol.iterator] !== 'function') throw new R.E.TypeError(iface + " constructor: Argument 1 can't be converted to a sequence.");
    return [...parts];
  };
  const consumeBody = (brand, iface, member) => {
    if (brand.over.bodyUsed) return R.E.Promise.reject(new R.E.TypeError(iface + '.' + member + ': Body has already been consumed.'));
    brand.over.bodyUsed = true;
    return R.E.Promise.resolve(brand.bytes || new R.E.Uint8Array(0));
  };
  const headerList = headers => brandFor(headers).list || (brandFor(headers).list = []);
  const newHeaders = init => {
    const headers = create('Headers');
    const list = headerList(headers);
    if (init !== undefined && init !== null) {
      const entries = typeof init[Symbol.iterator] === 'function' ? [...init] : Object.keys(init).map(name => [name, init[name]]);
      for (const [name, value] of entries) list.push([String(name).toLowerCase(), String(value).trim()]);
    }
    return headers;
  };
  // pairsOf 返回接口实例当前待迭代的键值对；Headers 按名称字典序排列并合并同名值（set-cookie 按 Fetch 规范不合并）
  const pairsOf = (iface, brand) => {
    const list = brand.list || [];
    if (iface !== 'Headers') return list;
    const names = [...new R.E.Set(list.map(([name]) => name))].sort();
    return names.flatMap(name => {
      const values = list.filter(([item]) => item === name).map(([, value]) => value);
      return name === 'set-cookie' ? values.map(value => [name, value]) : [[name, values.join(', ')]];
    });
  };
  // iteratorProto 返回接口默认迭代器的原型，原型链接到 %IteratorPrototype%
  const iteratorProto = iface => {
    if (getIteratorProtos()[iface]) return getIteratorProtos()[iface];
    const proto = R.E.Object.create(R.E.iterProto);
    const realm = R;
    const next = nativeFunction('next', function next() {
      const prev = R; R = realm;
      try {
        const state = getIteratorStates().get(this);
        const pairs = pairsOf(state.iface, state.brand);
        if (state.index >= pairs.length) return Object.assign(new R.E.Object(), { value: undefined, done: true });
        const [key, value] = pairs[state.index++];
        return Object.assign(new R.E.Object(), { value: state.kind === 'key' ? key : state.kind === 'value' ? value : R.E.Array.of(key, value), done: false });
      } finally { R = prev; }
    }, 0);
    define(proto, 'next', { configurable: true, enumerable: true, writable: true, value: next });
    define(proto, Symbol.toStringTag, { configurable: true, value: iface + ' Iterator' });
    return (getIteratorProtos()[iface] = proto);
  };
  // pairIterator 返回 entries、keys 或 values 的迭代器，maplike 接口用 Map 迭代器
  const pairIterator = (iface, brand, kind) => {
    if (!pairIterables.has(iface)) {
      const map = new R.E.Map(pairsOf(iface, brand));
      return kind === 'key' ? map.keys() : kind === 'value' ? map.values() : map.entries();
    }
    const iterator = R.E.Object.create(iteratorProto(iface));
    getIteratorStates().set(iterator, { iface, brand, kind, index: 0 });
    return iterator;
  };
  // percentDecodeText 按 application/x-www-form-urlencoded 解析器解码一个名称或值
  const percentDecodeText = text => {
    const bytes = utf8Encode(text.replace(/\+/g, ' '));
    const output = [];
    const hex = byte => (byte >= 0x30 && byte <= 0x39) || (byte >= 0x41 && byte <= 0x46) || (byte >= 0x61 && byte <= 0x66);
    for (let index = 0; index < bytes.length; index++) {
      if (bytes[index] === 0x25 && index + 2 < bytes.length && hex(bytes[index + 1]) && hex(bytes[index + 2])) {
        output.push(parseInt(String.fromCharCode(bytes[index + 1], bytes[index + 2]), 16));
        index += 2;
      } else output.push(bytes[index]);
    }
    return utf8Decode(output, { pending: [] }, false, false);
  };
  const parseQuery = text => text.split('&').filter(Boolean).map(part => {
    const index = part.indexOf('=');
    return index < 0 ? [percentDecodeText(part), ''] : [percentDecodeText(part.slice(0, index)), percentDecodeText(part.slice(index + 1))];
  });
  // serializeForm 按 application/x-www-form-urlencoded 序列化器编码一个名称或值
  const serializeForm = text => {
    let output = '';
    for (const byte of utf8Encode(text)) {
      if (byte === 0x20) output += '+';
      else if ((byte >= 0x30 && byte <= 0x39) || (byte >= 0x41 && byte <= 0x5a) || (byte >= 0x61 && byte <= 0x7a) || byte === 0x2a || byte === 0x2d || byte === 0x2e || byte === 0x5f) output += String.fromCharCode(byte);
      else output += '%' + (byte < 16 ? '0' : '') + byte.toString(16).toUpperCase();
    }
    return output;
  };
  const serializeQuery = list => list.map(([name, value]) => serializeForm(name) + '=' + serializeForm(value)).join('&');
  const updateQuery = brand => {
    if (!brand.url) return;
    const owner = brandFor(brand.url);
    owner.url = R.host.updateURL(owner.url.href, 'search', serializeQuery(brand.list));
  };
  const newParams = (list, url) => {
    const params = create('URLSearchParams');
    Object.assign(brandFor(params), { list, url });
    return params;
  };
  // parseURLRecord 以可选基址解析 URL，返回 [record, text]；base 本身无效时 text 指向 base，否则指向 input，供报错消息定位出错参数
  const parseURLRecord = (input, base) => {
    const text = String(input);
    if (base === undefined) return [R.host.parseURL(text), text];
    const baseRecord = R.host.parseURL(String(base));
    if (baseRecord === null) return [null, String(base)];
    return [R.host.parseURL(text, baseRecord.href), text];
  };
  const newURL = record => {
    const url = create('URL');
    const brand = brandFor(url);
    brand.url = record;
    brand.params = newParams(parseQuery(record.search.slice(1)), url);
    return url;
  };
  const setURLField = (brand, field, value) => {
    const record = R.host.updateURL(brand.url.href, field, String(value));
    if (record === null) throw new R.E.TypeError('URL.href setter: ' + String(value) + ' is not a valid URL.');
    brand.url = record;
    if (field === 'href' || field === 'search') brandFor(brand.params).list = parseQuery(record.search.slice(1));
  };
  const cookieItems = () => {
    const document = R.api.singleton('document');
    const text = String(readValue(document, brandFor(document), 'cookie') || '');
    return R.E.Array.from(text.split(';').map(part => part.trim()).filter(Boolean), part => {
      const index = part.indexOf('=');
      return Object.assign(new R.E.Object(), index < 0 ? { name: '', value: part } : { name: part.slice(0, index), value: part.slice(index + 1) });
    });
  };
  const descendants = (root, accept) => {
    const found = [];
    walk(root, node => { if (accept(node)) found.push(node); });
    return found;
  };
  const layoutRect = element => {
    if (brandFor(element).rect) return brandFor(element).rect;
    if (R.realmName === 'top' && (element === R.api.singleton('document.body') || element === R.api.singleton('document.documentElement'))) {
      return [0, 0, R.g.innerWidth, R.g.innerHeight];
    }
    return [0, 0, 0, 0];
  };
  const rect = (iface, [x, y, width, height]) => {
    const object = create(iface);
    Object.assign(brandFor(object).over, { x, y, width, height, top: y, left: x, right: x + width, bottom: y + height });
    return object;
  };
  // refreshTime 将 IntersectionObserverEntry.time 对齐到 60 Hz 帧边界（每页共享相位 R.framePhase，单位 ms，保留 2 位小数）
  const refreshTime = () => {
    const frame = 1000 / 60;
    const now = R.host.performanceNow();
    return Math.max(0, Math.round((Math.floor((now - R.framePhase) / frame) * frame + R.framePhase) * 100) / 100);
  };
  const intersectionEntries = targets => R.E.Array.from(targets, target => {
    const bounds = layoutRect(target);
    const viewport = R.realmName === 'top' ? [0, 0, R.g.innerWidth, R.g.innerHeight] : [0, 0, 0, 0];
    const intersecting = bounds[2] > 0 && bounds[3] > 0 && viewport[2] > 0;
    const entry = create('IntersectionObserverEntry');
    Object.assign(brandFor(entry).over, {
      time: refreshTime(),
      rootBounds: rect('DOMRectReadOnly', viewport),
      boundingClientRect: rect('DOMRectReadOnly', bounds),
      intersectionRect: rect('DOMRectReadOnly', intersecting ? bounds : [0, 0, 0, 0]),
      isIntersecting: intersecting,
      intersectionRatio: intersecting ? 1 : 0,
      target,
    });
    return entry;
  });
  const eventInit = (event, type, init) => {
    const brand = brandFor(event);
    brand.over.type = String(type);
    brand.over.timeStamp = R.g.performance ? R.g.performance.now() : 0;
    if (init && typeof init === 'object') {
      for (const name of attributesOf(brand.iface)) {
        if (name === 'isTrusted' || name === 'type' || init[name] === undefined) continue;
        brand.over[name] = coerceLike(brand.values[name] || defaultFor(brand.iface, name), init[name]);
      }
    }
    return event;
  };
  const attributesOf = iface => {
    if (R.shape.attributeCache.has(iface)) return R.shape.attributeCache.get(iface);
    const names = [];
    for (let current = iface; current; current = R.shape.interfaces.parents[current]) {
      if (hasInterface(current)) for (const entry of R.shape.members(current)) if (entry.k === 'a') names.push(entry.n);
    }
    R.shape.attributeCache.set(iface, names);
    return names;
  };
  const elementFor = (document, name) => {
    const tag = String(name).toLowerCase();
    const iface = R.shape.tagMap[tag] || (tag.includes('-') ? 'HTMLElement' : 'HTMLUnknownElement');
    const element = create(iface, R.shape.defaults[iface]);
    const brand = brandFor(element);
    brand.tag = tag;
    brand.document = document;
    return element;
  };
  Object.assign(getters, {
    '*.parentNode': brand => brand.parent || null,
    '*.parentElement': brand => brand.parent && isElement(brand.parent) ? brand.parent : null,
    '*.childNodes': function (brand) { return liveCollection(this, 'childNodes', 'NodeList', () => childrenOf(brand).slice()); },
    'NodeList.length': brand => brand.items ? brand.items.length : 0,
    'HTMLCollection.length': brand => brand.items ? brand.items.length : 0,
    'CharacterData.length': brand => dataOf(brand).length,
    '*.children': function (brand) { return liveCollection(this, 'children', 'HTMLCollection', () => childrenOf(brand).filter(isElement)); },
    '*.firstChild': brand => childrenOf(brand)[0] || null,
    '*.lastChild': brand => childrenOf(brand)[childrenOf(brand).length - 1] || null,
    '*.firstElementChild': brand => childrenOf(brand).find(isElement) || null,
    '*.lastElementChild': brand => childrenOf(brand).filter(isElement).pop() || null,
    '*.childElementCount': brand => childrenOf(brand).filter(isElement).length,
    '*.isConnected': function () { return connected(this); },
    '*.nextSibling': function (brand) { if (!brand.parent) return null; const list = childrenOf(brandFor(brand.parent)); return list[list.indexOf(this) + 1] || null; },
    '*.previousSibling': function (brand) { if (!brand.parent) return null; const list = childrenOf(brandFor(brand.parent)); return list[list.indexOf(this) - 1] || null; },
    'Document.documentElement': brand => childrenOf(brand).find(isElement) || null,
    'Document.head': brand => { const root = childrenOf(brand).find(isElement); return root ? childrenOf(brandFor(root)).find(node => brandFor(node).tag === 'head') || null : null; },
    'Document.body': brand => { const root = childrenOf(brand).find(isElement); return root ? childrenOf(brandFor(root)).find(node => brandFor(node).tag === 'body') || null : null; },
    '*.ownerDocument': brand => R.host.isA(brand.iface, 'Document') ? null : (brand.document || R.api.singleton('document')),
    'Element.tagName': brand => tagName(brand),
    '*.textContent': brand => R.host.isA(brand.iface, 'Document') || R.host.isA(brand.iface, 'DocumentType') ? null : textOf(brand),
    'Element.innerHTML': brand => serializeChildren(brand),
    'Element.outerHTML': function () { return serializeNode(this, null); },
    'FontFaceSet.ready': function (brand) { return brand.ready || (brand.ready = R.E.Promise.resolve(this)); },
    'Element.localName': brand => brand.tag,
    'Node.baseURI': function (brand) {
      const doc = R.host.isA(brand.iface, 'Document') ? this : (brand.document || R.api.singleton('document'));
      return documentBaseURI(doc);
    },
    'HTMLBaseElement.href': brand => {
      const raw = attribute(brand, 'href');
      const fallback = documentFallbackBaseURI(brand.document);
      if (raw === null) return fallback;
      const [record] = parseURLRecord(raw, fallback);
      return record !== null ? record.href : raw;
    },
    'HTMLImageElement.src': brand => {
      const raw = attribute(brand, 'src');
      return raw === null ? '' : resolveURL(raw, brand.document);
    },
    'HTMLImageElement.width': brand => {
      const attr = attribute(brand, 'width');
      if (attr !== null) {
        const parsed = parseInt(attr, 10);
        if (!Number.isNaN(parsed) && parsed >= 0) return parsed;
      }
      return brand.over.naturalWidth || 0;
    },
    'HTMLImageElement.height': brand => {
      const attr = attribute(brand, 'height');
      if (attr !== null) {
        const parsed = parseInt(attr, 10);
        if (!Number.isNaN(parsed) && parsed >= 0) return parsed;
      }
      return brand.over.naturalHeight || 0;
    },
    'Node.nodeName': function (brand) { if (R.host.isA(brand.iface, 'Element') && brand.tag) return tagName(brand); const encoded = brand.values.nodeName || defaultFor(brand.iface, 'nodeName'); return encoded ? decode(encoded) : undefined; },
    'Element.id': brand => attribute(brand, 'id') || '',
    'Element.className': brand => attribute(brand, 'class') || '',
    'HTMLIFrameElement.contentWindow': function (brand) { if (!brand.contentWindow && connected(this) && R.host.createIframeWindow) brand.contentWindow = R.host.createIframeWindow(); return brand.contentWindow || null; },
    'HTMLElement.offsetHeight': function () { return layoutHeight(this); },
    'HTMLIFrameElement.src': brand => {
      const raw = attribute(brand, 'src');
      return raw === null ? '' : resolveURL(raw, brand.document);
    },
    'Window.length': () => Object.getOwnPropertyNames(R.g).filter(name => /^\d+$/.test(name)).length,
    'HTMLElement.style': brand => {
      let style = brand.cache !== null ? brand.cache.get('style') : undefined;
      if (!style) {
        style = create('CSSStyleProperties');
        brandFor(style).owner = brand;
        (brand.cache || (brand.cache = new R.E.Map())).set('style', style);
      }
      return style;
    },
    'HTMLIFrameElement.contentDocument': function (brand) { const window = getters['HTMLIFrameElement.contentWindow'].call(this, brand); return window ? window.document : null; },
    'Event.target': brand => brand.over.target === undefined ? null : brand.over.target,
    'Storage.length': brand => storageKeys(storageArea(brand)).length,
    'Performance.timeOrigin': brand => brand.timeOrigin !== undefined ? brand.timeOrigin : R.host.timeOrigin,
    'UserActivation.hasBeenActive': () => R.userActivation.at !== null,
    'UserActivation.isActive': () => R.userActivation.at !== null && R.host.timeOrigin + R.host.performanceNow() - R.userActivation.at < transientActivationMs,
    'Document.cookie': () => '',
  });
  Object.assign(setters, {
    'HTMLBaseElement.href': (brand, value) => { (brand.attrs || (brand.attrs = new R.E.Map())).set('href', String(value)); },
    'HTMLImageElement.src': function (brand, value) {
      const text = String(value);
      (brand.attrs || (brand.attrs = new R.E.Map())).set('src', text);
      trustedImage(this, brand, text);
    },
    'HTMLImageElement.width': (brand, value) => {
      (brand.attrs || (brand.attrs = new R.E.Map())).set('width', String(Number(value) >>> 0));
    },
    'HTMLImageElement.height': (brand, value) => {
      (brand.attrs || (brand.attrs = new R.E.Map())).set('height', String(Number(value) >>> 0));
    },
    'HTMLIFrameElement.src': function (brand, value) {
      const text = String(value);
      (brand.attrs || (brand.attrs = new R.E.Map())).set('src', text);
      const address = resolveURL(text, brand.document);
      if (brand.contentWindow && connected(this) && /^https?:/i.test(address) && R.host.loadFrame) navigateFrame(this, brand, address);
    },
    'Element.id': (brand, value) => { (brand.attrs || (brand.attrs = new R.E.Map())).set('id', String(value)); },
    'CharacterData.data': (brand, value) => setCharacterData(brand, String(value)),
    'Node.nodeValue': (brand, value) => { if (isCharacterData(brand)) setCharacterData(brand, value === null ? '' : String(value)); },
    '*.textContent': function (brand, value) {
      const text = value === null ? '' : String(value);
      if (isCharacterData(brand)) return setCharacterData(brand, text);
      if (R.host.isA(brand.iface, 'Document') || R.host.isA(brand.iface, 'DocumentType')) return;
      for (const child of childrenOf(brand).slice()) detach(child);
      if (text !== '') insert(this, R.api.singleton('document').createTextNode(text), null);
    },
    'Element.className': (brand, value) => { (brand.attrs || (brand.attrs = new R.E.Map())).set('class', String(value)); },
    'HTMLTextAreaElement.value': (brand, value) => { brand.over.value = String(value).replace(/\r\n?/g, '\n'); },
    'HTMLInputElement.value': (brand, value) => { brand.over.value = String(value).replace(/[\r\n]/g, ''); },
    'Document.cookie': (brand, value) => {
      const [pair, ...attributes] = String(value).split(';');
      const index = pair.indexOf('=');
      const name = index < 0 ? '' : pair.slice(0, index).trim();
      const content = (index < 0 ? pair : pair.slice(index + 1)).trim();
      let expired = false;
      for (const attribute of attributes) {
        const separator = attribute.indexOf('=');
        const key = (separator < 0 ? attribute : attribute.slice(0, separator)).trim().toLowerCase();
        const setting = separator < 0 ? '' : attribute.slice(separator + 1).trim();
        if (key === 'max-age' && /^-?\d+$/.test(setting) && Number(setting) <= 0) expired = true;
        if (key === 'expires' && Date.parse(setting) <= Date.now()) expired = true;
      }
      const items = cookieItems();
      const existing = items.find(item => item.name === name);
      if (expired) items.splice(items.indexOf(existing), existing ? 1 : 0);
      else if (existing) existing.value = content;
      else items.push({ name, value: content });
      brand.over.cookie = items.map(item => item.name === '' ? item.value : item.name + '=' + item.value).join('; ');
    },
  });
  const navigationEntries = () => {
    const entry = R.api.singleton('performance.navigationEntry');
    return entry ? R.E.Array.of(entry) : new R.E.Array();
  };
  const lookupKnownMedia = (text, parsed) => {
    const raw = R.shape.mediaQueries;
    if (!raw) return null;
    const direct = raw[text];
    if (Array.isArray(direct)) return direct;
    if (!parsed) return null;
    if (!R.shape.normalizedMediaQueries) {
      const map = Object.create(null);
      for (const [key, entry] of Object.entries(raw)) {
        const item = parseMediaFeature(key);
        if (item && (!(item.canon in map) || key === item.canon)) map[item.canon] = entry;
      }
      R.shape.normalizedMediaQueries = map;
    }
    return R.shape.normalizedMediaQueries[parsed.canon] || null;
  };
  // evaluateMediaQuery 优先匹配形状表 mediaQueries，对其余视口/配色/指针/分辨率特性按当前 Realm 状态动态求值
  const evaluateMediaQuery = text => {
    const parsed = parseMediaFeature(text);
    const known = lookupKnownMedia(text, parsed);
    if (!parsed) {
      return { media: known ? known[1] : text, matches: known ? Boolean(R.realmName === 'top' ? known[0] : known[2]) : false };
    }
    const { name, val, canon } = parsed;
    if (name === 'prefers-color-scheme') {
      if (val === null) return { media: canon, matches: true };
      if (val === 'dark' || val === 'light') {
        const media = known ? known[1] : canon;
        if (R.profile.colorScheme === 'dark' || R.profile.colorScheme === 'light') return { media, matches: R.profile.colorScheme === val };
        return { media, matches: known ? Boolean(R.realmName === 'top' ? known[0] : known[2]) : false };
      }
      return { media: text, matches: false };
    }
    if (name === 'any-pointer' && val === 'coarse' && Number(R.g.navigator && R.g.navigator.maxTouchPoints) > 0) {
      return { media: known ? known[1] : canon, matches: true };
    }
    if (name === 'orientation' && (val === 'portrait' || val === 'landscape')) {
      const w = Number(R.g.innerWidth);
      const h = Number(R.g.innerHeight);
      const media = known ? known[1] : canon;
      if (Number.isFinite(w) && Number.isFinite(h)) return { media, matches: val === 'portrait' ? h >= w : w > h };
      return { media, matches: known ? Boolean(R.realmName === 'top' ? known[0] : known[2]) : false };
    }
    let prefix = '';
    let base = name;
    if (name.startsWith('min-')) { prefix = 'min'; base = name.slice(4); }
    else if (name.startsWith('max-')) { prefix = 'max'; base = name.slice(4); }
    if ((base === 'width' || base === 'height' || base === 'device-width' || base === 'device-height') && val !== null) {
      const dim = parseMediaDimension(val);
      if (!dim) return { media: text, matches: false };
      const scale = dim.unit === '' ? (dim.num === 0 ? 1 : 0) : (mediaLengthUnits[dim.unit] || 0);
      if (!scale) return { media: text, matches: false };
      const px = dim.num * scale;
      const canonUnit = dim.unit === '' ? 'px' : dim.unit;
      const media = '(' + name + ': ' + String(dim.num === 0 ? 0 : dim.num) + canonUnit + ')';
      const actual = base.startsWith('device-')
        ? (R.g.screen ? Number(base === 'device-width' ? R.g.screen.width : R.g.screen.height) : NaN)
        : Number(base === 'width' ? R.g.innerWidth : R.g.innerHeight);
      if (!Number.isFinite(actual)) return { media, matches: false };
      const matches = prefix === 'min' ? actual >= px : prefix === 'max' ? actual <= px : actual === px;
      return { media, matches };
    }
    if (base === 'resolution' && val !== null) {
      const dim = parseMediaDimension(val);
      if (!dim || dim.num < 0) return { media: text, matches: false };
      const scale = mediaResolutionUnits[dim.unit] || 0;
      if (!scale) return { media: text, matches: false };
      const target = dim.num * scale;
      const media = '(' + name + ': ' + String(dim.num === 0 ? 0 : dim.num) + dim.unit + ')';
      const dpr = Number(R.g.devicePixelRatio);
      if (!(dpr > 0)) return { media, matches: false };
      const matches = prefix === 'min' ? dpr + 1e-6 >= target : prefix === 'max' ? dpr - 1e-6 <= target : Math.abs(dpr - target) < 1e-4;
      return { media, matches };
    }
    if (known) return { media: known[1], matches: Boolean(R.realmName === 'top' ? known[0] : known[2]) };
    return { media: text, matches: false };
  };
  const styleOf = element => {
    const brand = brandFor(element);
    const style = brand && brand.cache !== null ? brand.cache.get('style') : undefined;
    return style ? brandFor(style).over : {};
  };
  const layoutHeight = element => {
    const brand = brandFor(element);
    if (!brand || !connected(element)) return 0;
    const style = styleOf(element);
    if (style.display === 'none') return 0;
    const explicit = pixels(style.height);
    if (explicit !== null) return explicit;
    const elements = childrenOf(brand).filter(isElement);
    if (elements.length) return elements.reduce((sum, child) => sum + layoutHeight(child), 0);
    const text = textOf(brand);
    if (!text) return 0;
    return pixels(style.lineHeight) ?? Math.round((pixels(style.fontSize) || 16) * 1.2);
  };
  // trustedImage 按 Firefox 图片状态机加载图片，递增 brand.imageLoadSeq 使前一次未完成加载失效
  // 规则见 aistudio/waa/waa.md「5. 提示词、事件与受保护请求 / /generate_204 与页面图片」
  const trustedImage = (element, brand, source) => {
    const seq = (brand.imageLoadSeq = (brand.imageLoadSeq || 0) + 1);
    brand.over.complete = false;
    brand.over.currentSrc = '';
    brand.over.naturalWidth = 0;
    brand.over.naturalHeight = 0;
    const absolute = resolveURL(source, brand.document);
    const realm = R;
    const finish = (loaded, width = 0, height = 0) => {
      const prev = R; R = realm;
      try {
      if (brand.imageLoadSeq !== seq) return;
      brand.over.currentSrc = absolute;
      brand.over.complete = true;
      brand.over.naturalWidth = loaded ? width : 0;
      brand.over.naturalHeight = loaded ? height : 0;
      const event = create('Event');
      Object.assign(brandFor(event).over, { type: loaded ? 'load' : 'error', timeStamp: R.host.performanceNow(), isTrusted: true });
      dispatch(element, event);
      } finally { R = prev; }
    };
    if (/^data:/i.test(absolute)) {
      const decoded = R.host.decodeDataImage(absolute);
      R.host.queueTask(0, () => finish(decoded.ok, decoded.width, decoded.height));
      return;
    }
    if (/^blob:/i.test(absolute)) {
      const entry = R.host.blobURLs.get(absolute);
      let decoded = { ok: false, width: 0, height: 0 };
      if (entry) {
        const raw = entry.bytes.byteOffset === 0 && entry.bytes.byteLength === entry.bytes.buffer.byteLength ? entry.bytes.buffer : entry.bytes.slice().buffer;
        decoded = R.host.decodeBlobImage(raw, entry.type);
      }
      R.host.queueTask(0, () => finish(decoded.ok, decoded.width, decoded.height));
      return;
    }
    if (/^https?:/i.test(absolute) && R.host.loadImage) R.host.loadImage(absolute, loaded => finish(Boolean(loaded), loaded ? 1 : 0, loaded ? 1 : 0));
    else R.host.queueTask(0, () => finish(false, 0, 0));
  };
  const trusted = (brand, method, iface, args) => {
    const rule = brand.rules[method];
    if (typeof rule !== 'function') throw new R.E.TypeError("Policy " + readValue(null, brand, 'name') + "'s TrustedTypePolicyOptions did not specify a '" + method + "' member.");
    const value = rule(...args);
    const text = value === undefined || value === null ? '' : String(value);
    const object = create(iface);
    brandFor(object).text = text;
    if (iface === 'TrustedScript') R.host.trust(object, text);
    return object;
  };
  // storageArea 返回同 VM 内顶层与 iframe 共享的存储区，账户初始条目按键名排序写入
  // 依据见 aistudio/waa/waa.md「4. Firefox 宿主与键顺序 / 宿主对象行为」
  const storageArea = brand => {
    const name = brand.area;
    if (!R.host.storage[name]) {
      const items = new R.E.Map();
      const restored = name === 'localStorage' ? R.profile.localStorage || {} : name === 'sessionStorage' ? R.profile.sessionStorage || {} : {};
      for (const key of Object.keys(restored).sort()) items.set(key, String(restored[key]));
      R.host.storage[name] = { items, table: null, used: 0, snapshot: name === 'localStorage' };
    }
    return R.host.storage[name];
  };
  // storageTable 返回当前 PLDHashTable 键表；area.used 单位为 ms
  // localStorage 对应 Firefox LSNG 快照，空闲满 5000 ms 后按存储区顺序重建；sessionStorage 常驻不重建
  const storageTable = area => {
    const now = Date.now();
    if (!area.table || (area.snapshot && now - area.used >= 5000)) {
      area.table = keyTable(3);
      for (const key of area.items.keys()) tableAdd(area.table, key);
    }
    area.used = now;
    return area.table;
  };
  const storageKeys = area => storageTable(area).keys.filter(key => key !== null);
  const storageSet = (area, key, value) => {
    const table = storageTable(area);
    if (!area.items.has(key)) tableAdd(table, key);
    area.items.set(key, value);
  };
  const storageRemove = (area, key) => {
    const table = storageTable(area);
    if (!area.items.has(key)) return;
    tableRemove(table, key);
    area.items.delete(key);
  };
  const domString = value => {
    if (typeof value === 'symbol') throw new R.E.TypeError("can't convert symbol to string");
    return String(value);
  };
  const requireArguments = (member, args, count) => {
    if (args.length < count) throw new R.E.TypeError(member + ': At least ' + count + (count === 1 ? ' argument' : ' arguments') + ' required, but only ' + args.length + ' passed');
  };
  // storageProxy 为 Storage 提供 WebIDL 命名属性代理，ownKeys 先按 PLDHashTable 槽位顺序输出可见存储键再接自有键
  function storageProxy(target, brand) {
    const realm = R;
    const named = key => {
      if (typeof key !== 'string') return false;
      const area = storageArea(brand);
      storageTable(area);
      if (!area.items.has(key) || hasOwn(target, key)) return false;
      const proto = reflectPrototype(target);
      return proto === null || !reflectHas(proto, key);
    };
    const proxy = new R.E.Proxy(target, {
      get(target, key, receiver) { const p = R; R = realm; try { return named(key) ? storageArea(brand).items.get(key) : reflectGet(target, key, receiver); } finally { R = p; } },
      has(target, key) { const p = R; R = realm; try { return named(key) || reflectHas(target, key); } finally { R = p; } },
      getOwnPropertyDescriptor(target, key) { const p = R; R = realm; try { return named(key) ? { value: storageArea(brand).items.get(key), writable: true, enumerable: true, configurable: true } : reflectDescriptor(target, key); } finally { R = p; } },
      defineProperty(target, key, descriptor) {
        const p = R; R = realm;
        try {
          if (typeof key !== 'string' || hasOwn(target, key)) return reflectDefine(target, key, descriptor);
          if (!('value' in descriptor) && !('writable' in descriptor)) throw new R.E.TypeError("can't define a getter/setter for element '" + JSON.stringify(key) + "' of Storage object");
          storageSet(storageArea(brand), key, domString(descriptor.value));
          return true;
        } finally { R = p; }
      },
      deleteProperty(target, key) { const p = R; R = realm; try { if (!named(key)) return reflectDelete(target, key); storageRemove(storageArea(brand), key); return true; } finally { R = p; } },
      ownKeys(target) { const p = R; R = realm; try { return storageKeys(storageArea(brand)).filter(named).concat(reflectOwnKeys(target)); } finally { R = p; } },
      preventExtensions() { throw new realm.E.TypeError("can't prevent extensions on this object"); },
    });
    R.brands.set(proxy, brand);
    return proxy;
  }
  Object.assign(methods, {
    'EventTarget.addEventListener': function (brand, [type, listener, options]) {
      const name = String(type);
      const parsed = listenerOptions(options);
      if (listener == null) return;
      if (parsed.signal && brandFor(parsed.signal).over.aborted) return;
      const list = listenersOf(brand).get(name) || [];
      if (list.some(entry => !entry.handler && entry.listener === listener && entry.capture === parsed.capture)) return;
      const entry = { listener, capture: parsed.capture, once: parsed.once, passive: parsed.passive === null ? defaultPassive(this, name) : parsed.passive, removed: false };
      listenersOf(brand).set(name, [...list, entry]);
      R.listenerCounts[name] = (R.listenerCounts[name] || 0) + 1;
      if (parsed.signal) { const realm = R; onAbort(parsed.signal, () => { const p = R; R = realm; try { removeListener(brand, name, entry); } finally { R = p; } }); }
    },
    'EventTarget.removeEventListener': (brand, [type, listener, options]) => {
      const name = String(type);
      const capture = captureOption(options);
      const entry = (listenersOf(brand).get(name) || []).find(item => !item.handler && item.listener === listener && item.capture === capture);
      if (entry) removeListener(brand, name, entry);
    },
    'EventTarget.dispatchEvent': function (brand, [event]) { brandOf(event, 'Event', 'dispatchEvent'); return dispatch(this, event); },
    'Node.appendChild': function (brand, [node]) { return insert(this, node, null); },
    'Node.insertBefore': function (brand, [node, before]) { return insert(this, node, before || null); },
    'Node.removeChild': function (brand, [node]) { detach(node); return node; },
    'Node.replaceChild': function (brand, [node, old]) { insert(this, node, old); detach(old); return old; },
    'Node.contains': function (brand, [node]) { if (node === this) return true; return walk(this, child => child === node); },
    'Node.hasChildNodes': brand => childrenOf(brand).length > 0,
    'Node.cloneNode': function (brand, [deep]) { return cloneTree(brand, Boolean(deep)); },
    'Element.remove': function () { detach(this); },
    'Element.append': function (brand, nodes) { for (const node of nodes) insert(this, typeof node === 'string' ? R.api.singleton('document').createTextNode(node) : node, null); },
    'Element.prepend': function (brand, nodes) { for (const node of nodes.reverse()) insert(this, typeof node === 'string' ? R.api.singleton('document').createTextNode(node) : node, childrenOf(brand)[0] || null); },
    'Element.getAttribute': (brand, [name]) => attribute(brand, String(name).toLowerCase()),
    'Element.setAttribute': function (brand, [name, value]) {
      const key = String(name).toLowerCase();
      const text = String(value);
      (brand.attrs || (brand.attrs = new R.E.Map())).set(key, text);
      if (brand.iface === 'HTMLImageElement' && key === 'src') trustedImage(this, brand, text);
    },
    'Element.removeAttribute': (brand, [name]) => {
      const key = String(name).toLowerCase();
      if (brand.attrs) brand.attrs.delete(key);
      if (brand.iface === 'HTMLImageElement' && key === 'src') {
        brand.imageLoadSeq = (brand.imageLoadSeq || 0) + 1;
        Object.assign(brand.over, { complete: true, currentSrc: '', naturalWidth: 0, naturalHeight: 0 });
      }
    },
    'Element.hasAttribute': (brand, [name]) => Boolean(brand.attrs && brand.attrs.has(String(name).toLowerCase())),
    'Element.getAttributeNames': brand => brand.attrs ? R.E.Array.from(brand.attrs.keys()) : new R.E.Array(),
    'Element.matches': function (brand, [selector]) { return matchesParsedSelector(this, parseSelector(String(selector), 'Element.matches')); },
    'Element.closest': function (brand, [selector]) {
      const parsed = parseSelector(String(selector), 'Element.closest');
      for (let node = this; node; node = brandFor(node)?.parent || null) {
        if (matchesParsedSelector(node, parsed)) return node;
      }
      return null;
    },
    'Element.getElementsByTagName': function (brand, [name]) {
      const tag = String(name);
      const lower = tag.toLowerCase();
      return liveCollection(this, 'tag:' + tag, 'HTMLCollection', () => descendants(this, node => isElement(node) && (tag === '*' || brandFor(node).tag === lower)));
    },
    'Element.getElementsByClassName': function (brand, [name]) {
      const text = String(name);
      const classes = text.split(/[ \t\n\f\r]+/).filter(Boolean);
      return liveCollection(this, 'class:' + text, 'HTMLCollection', () => classes.length ? descendants(this, node => isElement(node) && classes.every(item => String(attribute(brandFor(node), 'class') || '').split(/[ \t\n\f\r]+/).includes(item))) : []);
    },
    'Element.querySelector': function (brand, [selector]) { return queryFirst(this, selector, 'Element.querySelector'); },
    'Element.querySelectorAll': function (brand, [selector]) { return queryAll(this, selector, 'Element.querySelectorAll'); },
    'Element.getBoundingClientRect': function () { return rect('DOMRect', layoutRect(this)); },
    'HTMLElement.click': function () {
      const event = create('PointerEvent');
      Object.assign(brandFor(event).over, { type: 'click', bubbles: true, cancelable: true, composed: true, detail: 0, view: null, pointerId: -1, pointerType: '', width: 1, height: 1, pressure: 0, isPrimary: true, altitudeAngle: Math.PI / 2, azimuthAngle: 0, timeStamp: R.host.performanceNow() });
      dispatch(this, event);
    },
    'IntersectionObserver.observe': function (brand, [target]) {
      brandOf(target, 'Element', 'observe');
      if (!brand.targets.includes(target)) brand.targets.push(target);
      const observer = this;
      const realm = R; R.host.queueTask(16, () => { const p = R; R = realm; try { if (brand.targets.includes(target)) brand.callback.call(observer, intersectionEntries([target]), observer); } finally { R = p; } });
    },
    'IntersectionObserver.unobserve': (brand, [target]) => { brand.targets = brand.targets.filter(item => item !== target); },
    'IntersectionObserver.disconnect': brand => { brand.targets = []; },
    'IntersectionObserver.takeRecords': () => new R.E.Array(),
    'Element.getClientRects': () => collection('DOMRectList', []),
    'Document.createElement': function (brand, [name]) { return elementFor(this, name); },
    'Document.createElementNS': function (brand, [, name]) { return elementFor(this, name); },
    'Document.createTextNode': function (brand, [data]) { const node = create('Text'); brandFor(node).over.data = String(data); brandFor(node).over.textContent = String(data); brandFor(node).over.nodeValue = String(data); brandFor(node).document = this; return node; },
    'Document.createComment': function (brand, [data]) { const node = create('Comment'); brandFor(node).over.data = String(data); brandFor(node).document = this; return node; },
    'Document.createDocumentFragment': function () { const node = create('DocumentFragment'); brandFor(node).document = this; return node; },
    'Document.createEvent': (brand, [type]) => {
      const iface = eventInterfaces[String(type).toLowerCase()];
      if (!iface || !hasInterface(iface)) throw domException('Operation is not supported', 'NotSupportedError');
      const event = create(iface);
      brandFor(event).over.timeStamp = R.g.performance ? R.g.performance.now() : 0;
      return event;
    },
    'Document.createRange': () => create('Range'),
    'Document.getElementById': function (brand, [id]) { let found = null; walk(this, node => { if (isElement(node) && attribute(brandFor(node), 'id') === String(id)) { found = node; return true; } }); return found; },
    'Document.getElementsByTagName': function (brand, args) { return methods['Element.getElementsByTagName'].call(this, brand, args); },
    'Document.getElementsByClassName': function (brand, args) { return methods['Element.getElementsByClassName'].call(this, brand, args); },
    'Document.querySelector': function (brand, [selector]) { return queryFirst(this, selector, 'Document.querySelector'); },
    'Document.querySelectorAll': function (brand, [selector]) { return queryAll(this, selector, 'Document.querySelectorAll'); },
    'DocumentFragment.querySelector': function (brand, [selector]) { return queryFirst(this, selector, 'DocumentFragment.querySelector'); },
    'DocumentFragment.querySelectorAll': function (brand, [selector]) { return queryAll(this, selector, 'DocumentFragment.querySelectorAll'); },
    'Document.hasFocus': () => Boolean(R.profile.hasFocus),
    'Event.initEvent': (brand, [type, bubbles, cancelable]) => { brand.over.type = String(type); brand.over.bubbles = Boolean(bubbles); brand.over.cancelable = Boolean(cancelable); },
    'UIEvent.initUIEvent': (brand, [type, bubbles, cancelable, view, detail]) => { Object.assign(brand.over, { type: String(type), bubbles: Boolean(bubbles), cancelable: Boolean(cancelable), view: view === undefined ? null : view, detail: Number(detail) || 0 }); },
    'MouseEvent.initMouseEvent': (brand, args) => {
      const names = ['type', 'bubbles', 'cancelable', 'view', 'detail', 'screenX', 'screenY', 'clientX', 'clientY', 'ctrlKey', 'altKey', 'shiftKey', 'metaKey', 'button', 'relatedTarget'];
      names.forEach((name, index) => { if (index < args.length) brand.over[name] = coerceLike(brand.values[name], args[index]); });
    },
    'Event.preventDefault': brand => cancelEvent(brand),
    'Event.stopPropagation': brand => { brand.stop = true; },
    'Event.stopImmediatePropagation': brand => { brand.stop = true; brand.stopImmediate = true; },
    'Event.composedPath': brand => brand.path ? R.E.Array.from(brand.path) : new R.E.Array(),
    'IdleDeadline.timeRemaining': brand => brand.remaining(),
    'NodeList.item': (brand, [index]) => brand.items ? brand.items[index >>> 0] ?? null : null,
    'HTMLCollection.item': (brand, [index]) => brand.items ? brand.items[index >>> 0] ?? null : null,
    'HTMLCollection.namedItem': (brand, [name]) => { const key = String(name); return key && brand.items ? brand.items.find(node => attribute(brandFor(node), 'id') === key || attribute(brandFor(node), 'name') === key) ?? null : null; },
    'AbortController.abort': (brand, [reason]) => abortSignal(brand.over.signal, reason),
    'AbortSignal.throwIfAborted': brand => { if (brand.over.aborted) throw brand.over.reason; },
    'AbortSignal.abort:static': (brand, [reason]) => { const signal = newSignal(); Object.assign(brandFor(signal).over, { aborted: true, reason: reason === undefined ? domException('The operation was aborted. ', 'AbortError') : reason }); return signal; },
    'AbortSignal.timeout:static': (brand, [milliseconds]) => { const signal = newSignal(); const realm = R; R.host.queueTask(Number(milliseconds), () => { const p = R; R = realm; try { abortSignal(signal, domException('The operation timed out.', 'TimeoutError')); } finally { R = p; } }); return signal; },
    'AbortSignal.any:static': (brand, [signals]) => {
      const sources = [...signals];
      const signal = newSignal();
      const aborted = sources.find(source => brandFor(source).over.aborted);
      if (aborted) {
        Object.assign(brandFor(signal).over, { aborted: true, reason: brandFor(aborted).over.reason });
        return signal;
      }
      const realm = R; for (const source of sources) onAbort(source, () => { const p = R; R = realm; try { abortSignal(signal, brandFor(source).over.reason); } finally { R = p; } });
      return signal;
    },
    'Storage.getItem': (brand, args) => { requireArguments('Storage.getItem', args, 1); const area = storageArea(brand); const key = domString(args[0]); storageTable(area); return area.items.has(key) ? area.items.get(key) : null; },
    'Storage.setItem': (brand, args) => { requireArguments('Storage.setItem', args, 2); storageSet(storageArea(brand), domString(args[0]), domString(args[1])); },
    'Storage.removeItem': (brand, args) => { requireArguments('Storage.removeItem', args, 1); storageRemove(storageArea(brand), domString(args[0])); },
    'Storage.key': (brand, args) => { requireArguments('Storage.key', args, 1); const keys = storageKeys(storageArea(brand)); const index = args[0] >>> 0; return index < keys.length ? keys[index] : null; },
    'Storage.clear': brand => { const area = storageArea(brand); storageTable(area); area.items.clear(); area.table = keyTable(3); },
    'Location.toString': function (brand) { return readValue(this, brand, 'href'); },
    'Location.valueOf': function () { return this; },
    'Location.assign': () => {},
    'Location.replace': () => {},
    'Location.reload': () => {},
    'Permissions.query': (brand, [descriptor]) => { const status = create('PermissionStatus'); brandFor(status).over.name = String(descriptor && descriptor.name); brandFor(status).over.state = 'prompt'; return R.E.Promise.resolve(status); },
    'Navigator.javaEnabled': () => false,
    'Navigator.taintEnabled': () => false,
    'Navigator.getGamepads': () => new R.E.Array(),
    'Navigator.sendBeacon': () => true,
    'Performance.now': brand => (brand.performanceNow || R.host.performanceNow)(),
    // *.toJSON 为 WebIDL 默认 toJSON：按基类到子类顺序收集声明了 toJSON 的各级接口 getter
    // 原始值、带 toJSON 方法的对象及这类对象的数组原样收入，on<type> 事件处理属性与其他对象跳过
    '*.toJSON': function (brand) {
      const chain = [];
      for (let current = brand.iface; current && !ES.has(current); current = R.shape.interfaces.parents[current]) chain.unshift(current);
      const json = value => value === null || typeof value === 'string' || typeof value === 'number' || typeof value === 'boolean' || (value && typeof value.toJSON === 'function') ? value : undefined;
      const result = new R.E.Object();
      for (const iface of chain) {
        if (!hasInterface(iface) || !R.shape.members(iface).some(entry => entry.n === 'toJSON')) continue;
        for (const entry of R.shape.members(iface)) {
          if (entry.k !== 'a' || !entry.g || /^on[a-z]/.test(entry.n)) continue;
          const value = read(this, brand, entry.n, iface);
          const converted = Array.isArray(value) ? R.E.Array.from(value, json) : json(value);
          if (converted !== undefined && !(Array.isArray(converted) && converted.includes(undefined))) result[entry.n] = converted;
        }
      }
      return result;
    },
    'Performance.getEntries': () => navigationEntries(),
    'Performance.getEntriesByType': (brand, [type]) => String(type) === 'navigation' ? navigationEntries() : new R.E.Array(),
    'Performance.getEntriesByName': (brand, [name]) => R.E.Array.from(navigationEntries().filter(entry => readValue(entry, brandFor(entry), 'name') === String(name))),
    'HTMLCanvasElement.getContext': function (brand, [type]) { if (String(type) !== '2d') return null; if (!brand.context2d) { brand.context2d = create('CanvasRenderingContext2D'); brandFor(brand.context2d).over.canvas = this; } return brand.context2d; },
    'Window.getComputedStyle': () => create('CSSStyleProperties', R.shape.defaults.CSSStyleProperties),
    'Window.matchMedia': (brand, [query]) => {
      const list = create('MediaQueryList');
      Object.assign(brandFor(list).over, evaluateMediaQuery(String(query)));
      return list;
    },
    'Window.getSelection': () => R.api.singleton('selection') || create('Selection'),
    // requestAnimationFrame 时间戳对齐账户刷新率周期 R.frameMs 与每页共享相位 R.framePhase 且单调递增（单位 ms，保留 2 位小数）
    // 依据见 aistudio/waa/waa.md「4. Firefox 宿主与键顺序 / Realm 基础能力」
    'Window.requestAnimationFrame': (brand, [callback]) => {
      const frame = R.frameMs;
      const now = R.host.performanceNow();
      const next = Math.max(Math.floor((now - R.framePhase) / frame) * frame + R.framePhase + frame, R.animationFrameTime + frame);
      const handle = ++R.animationHandle;
      getAnimationCallbacks().add(handle);
      const realm = R; R.host.queueTask(Math.max(0, Math.ceil(next - now)), () => { const p = R; R = realm; try { if (getAnimationCallbacks().delete(handle)) { R.animationFrameTime = next; callback(Math.round(next * 100) / 100); } } finally { R = p; } });
      return handle;
    },
    'Window.cancelAnimationFrame': (brand, [id]) => { getAnimationCallbacks().delete(id); },
    // postMessage 支持 (msg, targetOrigin, transfer) 与 (msg, options) 两种重载，须先校验 origin 语法并完成克隆与 transfer
    // targetOrigin 匹配时排 0 ms 任务派发可信 MessageEvent，source 取调用方 Realm 窗口 incumbent()
    'Window.postMessage': function (brand, args) {
      const [message, second, third] = args;
      let targetOrigin = '/';
      let transfer = [];
      if (args.length >= 3 || (second !== undefined && second !== null && typeof second !== 'object' && typeof second !== 'function')) {
        targetOrigin = String(second);
        if (third !== undefined) transfer = [...third];
      } else if (second !== undefined && second !== null) {
        if (second.targetOrigin !== undefined) targetOrigin = String(second.targetOrigin);
        if (second.transfer !== undefined) transfer = [...second.transfer];
      }
      const origin = pageOrigin();
      let accepted = true;
      if (targetOrigin !== '*' && targetOrigin !== '/') {
        const parsed = urlOrigin(targetOrigin);
        if (parsed === null) throw domException('An invalid or illegal string was specified', 'SyntaxError');
        accepted = parsed === origin;
      }
      const data = cloneValue(message, transferMemory(transfer));
      if (!accepted) return;
      const source = R.host.incumbent();
      const realm = R; R.host.queueTask(0, () => {
        const p = R; R = realm;
        try {
          const event = create('MessageEvent');
          Object.assign(brandFor(event).over, { type: 'message', data, origin, lastEventId: '', source, ports: Object.freeze(new R.E.Array()), isTrusted: true, bubbles: false, cancelable: false, timeStamp: R.host.performanceNow() });
          dispatch(R.g, event);
        } finally { R = p; }
      });
    },
    'Window.structuredClone': (brand, [value, options]) => cloneValue(value, transferMemory(options && options.transfer !== undefined ? [...options.transfer] : [])),
    'TrustedTypePolicyFactory.createPolicy': (brand, [name, rules]) => { const policy = create('TrustedTypePolicy'); brandFor(policy).rules = rules || {}; brandFor(policy).over.name = String(name); return policy; },
    'TrustedTypePolicyFactory.isHTML': (brand, [value]) => Boolean(value && brandFor(value) && brandFor(value).iface === 'TrustedHTML'),
    'TrustedTypePolicyFactory.isScript': (brand, [value]) => Boolean(value && brandFor(value) && brandFor(value).iface === 'TrustedScript'),
    'TrustedTypePolicyFactory.isScriptURL': (brand, [value]) => Boolean(value && brandFor(value) && brandFor(value).iface === 'TrustedScriptURL'),
    'TrustedTypePolicy.createHTML': (brand, args) => trusted(brand, 'createHTML', 'TrustedHTML', args),
    'TrustedTypePolicy.createScript': (brand, args) => trusted(brand, 'createScript', 'TrustedScript', args),
    'TrustedTypePolicy.createScriptURL': (brand, args) => trusted(brand, 'createScriptURL', 'TrustedScriptURL', args),
    'TrustedHTML.toString': brand => brand.text === undefined ? '' : brand.text,
    'TrustedHTML.toJSON': brand => brand.text,
    'TrustedScript.toString': brand => brand.text,
    'TrustedScript.toJSON': brand => brand.text,
    'TrustedScriptURL.toString': brand => brand.text,
    'TrustedScriptURL.toJSON': brand => brand.text,
    'Window.focus': () => {},
    'Element.requestFullscreen': () => R.E.Promise.reject(new R.E.TypeError('Fullscreen request denied')),
    'Element.mozRequestFullScreen': () => R.E.Promise.reject(new R.E.TypeError('Fullscreen request denied')),
    'Element.requestPointerLock': () => R.E.Promise.reject(domException('The document is not focused.', 'WrongDocumentError')),
    'Document.exitFullscreen': () => R.E.Promise.reject(new R.E.TypeError('Not in fullscreen mode')),
    'Document.mozCancelFullScreen': () => R.E.Promise.reject(new R.E.TypeError('Not in fullscreen mode')),
    'Document.hasStorageAccess': () => R.E.Promise.resolve(true),
    'Document.requestStorageAccess': () => R.E.Promise.resolve(undefined),
    'WakeLock.request': () => {
      const sentinel = create('WakeLockSentinel');
      Object.assign(brandFor(sentinel).over, { released: false, type: 'screen', onrelease: null });
      return R.E.Promise.resolve(sentinel);
    },
    'WakeLockSentinel.release': function (brand) {
      if (!brand.over.released) {
        brand.over.released = true;
        const event = create('Event');
        Object.assign(brandFor(event).over, { type: 'release', isTrusted: true, timeStamp: R.host.performanceNow() });
        dispatch(this, event);
      }
      return R.E.Promise.resolve(undefined);
    },
    'CookieStore.get': (brand, args) => {
      if (args.length === 0) return R.E.Promise.reject(new R.E.TypeError('CookieStore.get: CookieStoreGetOptions must not be empty'));
      const name = args[0] !== null && typeof args[0] === 'object' ? String(args[0].name) : String(args[0]);
      return R.E.Promise.resolve(cookieItems().find(item => item.name === name) || null);
    },
    'CookieStore.getAll': (brand, args) => {
      const name = args.length === 0 || args[0] === undefined ? undefined : args[0] !== null && typeof args[0] === 'object' ? args[0].name : String(args[0]);
      return R.E.Promise.resolve(R.E.Array.from(cookieItems().filter(item => name === undefined || item.name === String(name))));
    },
    'GPU.requestAdapter': () => R.E.Promise.resolve(null),
    'MediaDevices.enumerateDevices': () => R.E.Promise.resolve(R.E.Array.from(R.profile.mediaInputs, kind => {
      const device = create('MediaDeviceInfo');
      Object.assign(brandFor(device).over, { deviceId: '', kind, label: '', groupId: '' });
      return device;
    })),
    'MediaDevices.getUserMedia': (brand, [constraints]) => {
      if (!constraints || (!constraints.audio && !constraints.video)) return R.E.Promise.reject(new R.E.TypeError('audio and/or video is required'));
      return pending();
    },
    'MediaDevices.getDisplayMedia': () => R.E.Promise.reject(domException('getDisplayMedia requires transient activation from a user gesture.', 'InvalidStateError')),
    'MediaDevices.selectAudioOutput': () => R.E.Promise.reject(domException('selectAudioOutput requires transient user activation.', 'InvalidStateError')),
    'StorageManager.persisted': () => R.E.Promise.resolve(false),
    'StorageManager.estimate': () => R.E.Promise.resolve(Object.assign(new R.E.Object(), { quota: 10737418240, usage: 0 })),
    'StorageManager.getDirectory': () => {
      const handle = create('FileSystemDirectoryHandle');
      Object.assign(brandFor(handle).over, { kind: 'directory', name: '' });
      return R.E.Promise.resolve(handle);
    },
    'Scheduler.yield': () => new R.E.Promise(resolve => R.host.queueTask(0, () => resolve(undefined))),
    'Scheduler.postTask': (brand, [callback, options]) => {
      if (typeof callback !== 'function') throw new R.E.TypeError('Scheduler.postTask: Argument 1 is not callable.');
      const delay = options && options.delay > 0 ? Number(options.delay) : 0;
      return new R.E.Promise((resolve, reject) => R.host.queueTask(delay, () => {
        try { resolve(callback()); } catch (error) { reject(error); }
      }));
    },
    'IDBFactory.databases': () => R.E.Promise.resolve(new R.E.Array()),
    'ServiceWorkerContainer.getRegistration': () => R.E.Promise.resolve(undefined),
    'ServiceWorkerContainer.getRegistrations': () => R.E.Promise.resolve(new R.E.Array()),
    'LockManager.query': () => R.E.Promise.resolve(Object.assign(new R.E.Object(), { held: new R.E.Array(), pending: new R.E.Array() })),
    'CredentialsContainer.get': () => R.E.Promise.reject(domException('CredentialsContainer request is not supported.', 'NotSupportedError')),
    'CredentialsContainer.create': () => R.E.Promise.reject(domException('CredentialsContainer request is not supported.', 'NotSupportedError')),
    'CredentialsContainer.preventSilentAccess': () => R.E.Promise.resolve(undefined),
    'CacheStorage.keys': () => R.E.Promise.resolve(new R.E.Array()),
    'CacheStorage.has': () => R.E.Promise.resolve(false),
    'CacheStorage.match': () => R.E.Promise.resolve(undefined),
    'CacheStorage.delete': () => R.E.Promise.resolve(false),
    'Response.error:static': () => {
      const response = constructors.Response([null, { status: 200 }]);
      Object.assign(brandFor(response).over, { type: 'error', status: 0, ok: false, statusText: '' });
      return response;
    },
    'Response.json:static': (brand, [data, init]) => {
      const text = R.E.JSON.stringify(data);
      if (text === undefined) throw new R.E.TypeError('Response.json: Value could not be serialized as JSON.');
      const supplied = headerList(newHeaders(init && init.headers)).some(([name]) => name === 'content-type');
      const response = constructors.Response([text, init]);
      if (!supplied) {
        const headers = brandFor(response).over.headers;
        brandFor(headers).list = headerList(headers).filter(([name]) => name !== 'content-type');
        headerList(headers).push(['content-type', 'application/json']);
      }
      return response;
    },
    'Notification.requestPermission:static': (brand, [callback]) => {
      if (typeof callback === 'function') R.host.queueTask(0, () => callback('default'));
      return R.E.Promise.resolve('default');
    },
    'Clipboard.read': () => R.E.Promise.reject(domException('Clipboard read request was blocked due to lack of user activation.', 'NotAllowedError')),
    'Clipboard.readText': () => R.E.Promise.reject(domException('Clipboard read request was blocked due to lack of user activation.', 'NotAllowedError')),
    'Blob.text': brand => R.E.Promise.resolve(bodyText(brand.bytes || new R.E.Uint8Array(0))),
    'Blob.arrayBuffer': brand => R.E.Promise.resolve((brand.bytes || new R.E.Uint8Array(0)).slice().buffer),
    'Blob.bytes': brand => R.E.Promise.resolve((brand.bytes || new R.E.Uint8Array(0)).slice()),
    'Blob.slice': (brand, [start, end, contentType]) => {
      const bytes = brand.bytes || new R.E.Uint8Array(0);
      const size = bytes.length;
      const clamp = (value, fallback) => { if (value === undefined) return fallback; const number = Math.trunc(Number(value)) || 0; return number < 0 ? Math.max(size + number, 0) : Math.min(number, size); };
      const from = clamp(start, 0);
      const to = clamp(end, size);
      const blob = blobFromParts('Blob', [bytes.slice(from, Math.max(from, to))], contentType);
      return blob;
    },
    'Response.text': (brand, args) => { const realm = R; return consumeBody(brand, 'Response', 'text').then(bytes => { const p = R; R = realm; try { return bodyText(bytes); } finally { R = p; } }); },
    'Response.json': (brand, args) => { const realm = R; return consumeBody(brand, 'Response', 'json').then(bytes => { const p = R; R = realm; try { return R.E.JSON.parse(bodyText(bytes)); } finally { R = p; } }); },
    'Response.arrayBuffer': (brand, args) => consumeBody(brand, 'Response', 'arrayBuffer').then(bytes => bytes.slice().buffer),
    'Response.bytes': (brand, args) => consumeBody(brand, 'Response', 'bytes').then(bytes => bytes.slice()),
    'Response.blob': (brand, args) => { const realm = R; return consumeBody(brand, 'Response', 'blob').then(bytes => { const p = R; R = realm; try { const type = brand.over.headers ? methods['Headers.get'](brandFor(brand.over.headers), ['content-type']) : null; return blobFromParts('Blob', [bytes], type === null ? '' : type); } finally { R = p; } }); },
    'URL.toString': brand => brand.url.href,
    'URL.toJSON': brand => brand.url.href,
    'URL.parse:static': (brand, [input, base]) => { const [record] = parseURLRecord(input, base); return record === null ? null : newURL(record); },
    'URL.canParse:static': (brand, [input, base]) => parseURLRecord(input, base)[0] !== null,
    'URL.createObjectURL:static': (brand, [object]) => {
      const target = R.host.brandCheck(object, 'Blob');
      if (!target) throw new R.E.TypeError('URL.createObjectURL: Argument 1 could not be converted to any of: Blob, MediaSource.');
      const url = 'blob:' + pageOrigin() + '/' + R.host.randomUUID();
      R.host.blobURLs.set(url, { bytes: target.bytes || new R.E.Uint8Array(0), type: String(target.over.type || '') });
      return url;
    },
    'URL.revokeObjectURL:static': (brand, [url]) => { R.host.blobURLs.delete(String(url)); },
    'URLSearchParams.append': (brand, [name, value]) => { brand.list.push([String(name), String(value)]); updateQuery(brand); },
    'URLSearchParams.delete': (brand, [name, value]) => {
      const key = String(name);
      brand.list = brand.list.filter(([item, itemValue]) => item !== key || (value !== undefined && itemValue !== String(value)));
      updateQuery(brand);
    },
    'URLSearchParams.get': (brand, [name]) => { const pair = brand.list.find(([item]) => item === String(name)); return pair ? pair[1] : null; },
    'URLSearchParams.getAll': (brand, [name]) => R.E.Array.from(brand.list.filter(([item]) => item === String(name)), ([, value]) => value),
    'URLSearchParams.has': (brand, [name, value]) => brand.list.some(([item, itemValue]) => item === String(name) && (value === undefined || itemValue === String(value))),
    'URLSearchParams.set': (brand, [name, value]) => {
      const key = String(name);
      const index = brand.list.findIndex(([item]) => item === key);
      if (index < 0) brand.list.push([key, String(value)]);
      else brand.list = brand.list.filter(([item], position) => item !== key || position === index).map((pair, position) => position === index ? [key, String(value)] : pair);
      updateQuery(brand);
    },
    'URLSearchParams.sort': brand => {
      brand.list = brand.list.map((pair, index) => [pair, index]).sort(([a, i], [b, j]) => a[0] < b[0] ? -1 : a[0] > b[0] ? 1 : i - j).map(([pair]) => pair);
      updateQuery(brand);
    },
    'URLSearchParams.toString': brand => serializeQuery(brand.list),
    'Crypto.getRandomValues': (brand, [array]) => {
      if (array === null || typeof array !== 'object') throw new R.E.TypeError('Crypto.getRandomValues: Argument 1 is not an object.');
      if (!integerArrays.has(typedArrayTag.call(array))) throw domException('The type of an object is incompatible with the expected type of the parameter associated to the object', 'TypeMismatchError');
      if (array.byteLength > 65536) throw domException('Crypto.getRandomValues: getRandomValues can only generate maximum 65536 bytes', 'QuotaExceededError');
      new R.E.Uint8Array(array.buffer, array.byteOffset, array.byteLength).set(new R.E.Uint8Array(R.host.randomBytes(array.byteLength)));
      return array;
    },
    'Crypto.randomUUID': () => R.host.randomUUID(),
    'Headers.get': (brand, [name]) => { const key = String(name).toLowerCase(); const values = (brand.list || []).filter(([item]) => item === key).map(([, value]) => value); return values.length ? values.join(', ') : null; },
    'Headers.has': (brand, [name]) => (brand.list || []).some(([item]) => item === String(name).toLowerCase()),
    'Headers.set': (brand, [name, value]) => { const key = String(name).toLowerCase(); brand.list = (brand.list || []).filter(([item]) => item !== key); brand.list.push([key, String(value).trim()]); },
    'Headers.append': (brand, [name, value]) => { (brand.list || (brand.list = [])).push([String(name).toLowerCase(), String(value).trim()]); },
    'Headers.delete': (brand, [name]) => { const key = String(name).toLowerCase(); brand.list = (brand.list || []).filter(([item]) => item !== key); },
    'SubtleCrypto.digest': (brand, [algorithm, data]) => {
      const bytes = bytesOf(data);
      if (bytes === null) return R.E.Promise.reject(new R.E.TypeError('SubtleCrypto.digest: Argument 2 could not be converted to any of: ArrayBufferView, ArrayBuffer.'));
      const name = String(algorithm !== null && typeof algorithm === 'object' ? algorithm.name : algorithm).toUpperCase();
      if (!digestNames[name]) return R.E.Promise.reject(domException('Operation is not supported', 'NotSupportedError'));
      const raw = R.host.digest(digestNames[name], bytes.buffer);
      const copy = new R.E.Uint8Array(raw.byteLength);
      copy.set(new R.E.Uint8Array(raw));
      return R.E.Promise.resolve(copy.buffer);
    },
    'TextEncoder.encode': (brand, [text]) => utf8Encode(text === undefined ? '' : String(text)),
    'TextEncoder.encodeInto': (brand, [text, target]) => {
      const source = String(text);
      let read = 0, written = 0;
      for (const character of source) {
        const encoded = utf8Encode(character);
        if (written + encoded.length > target.length) break;
        target.set(encoded, written);
        written += encoded.length;
        read += character.length;
      }
      return Object.assign(new R.E.Object(), { read, written });
    },
    'TextDecoder.decode': (brand, [input, options]) => {
      const bytes = input === undefined ? new R.E.Uint8Array(0) : bytesOf(input);
      const stream = Boolean(options && options.stream);
      let text;
      if (brand.over.encoding === 'utf-8') text = utf8Decode(bytes, brand.state, stream, brand.over.fatal);
      else {
        text = R.host.decodeText(brand.over.encoding, bytes.buffer, brand.over.fatal);
        if (text === null) throw new R.E.TypeError('TextDecoder.decode: Decoding failed.');
      }
      if (!brand.over.ignoreBOM && !brand.bomSeen && text.length > 0) {
        brand.bomSeen = true;
        if (text.charCodeAt(0) === 0xfeff) text = text.slice(1);
      }
      if (!stream) brand.bomSeen = false;
      return text;
    },
    'Window.blur': () => {},
  });
  for (const field of urlFields) {
    getters['URL.' + field] = brand => brand.url[field];
    if (field !== 'origin') setters['URL.' + field] = (brand, value) => setURLField(brand, field, value);
  }
  getters['URL.searchParams'] = brand => brand.params;
  getters['URLSearchParams.size'] = brand => brand.list.length;
  // PerformanceTiming 各属性为本 Realm 导航计时加 timeOrigin 的 Unix 毫秒值；未发生的卸载与重定向阶段保持为 0
  // 依据见 aistudio/waa/waa.md「4. Firefox 宿主与键顺序 / 宿主对象行为」
  for (const name of ['navigationStart', 'unloadEventStart', 'unloadEventEnd', 'redirectStart', 'redirectEnd', 'fetchStart', 'domainLookupStart', 'domainLookupEnd', 'connectStart', 'connectEnd', 'secureConnectionStart', 'requestStart', 'responseStart', 'responseEnd', 'domLoading', 'domInteractive', 'domContentLoadedEventStart', 'domContentLoadedEventEnd', 'domComplete', 'loadEventStart', 'loadEventEnd']) {
    getters['PerformanceTiming.' + name] = () => {
      if (name === 'navigationStart') return R.host.timeOrigin;
      const entry = navigationEntries()[0];
      const entryValue = field => entry ? readValue(entry, brandFor(entry), field) : 0;
      const value = name === 'domLoading' ? (R.profile.domLoading ?? entryValue('responseEnd')) : entryValue(name);
      return value === 0 && /^(unload|redirect)/.test(name) ? 0 : R.host.timeOrigin + value;
    };
  }
  getters['PerformanceObserver.supportedEntryTypes:static'] = () => R.E.Array.of('event', 'first-input', 'largest-contentful-paint', 'mark', 'measure', 'navigation', 'paint', 'resource');
  getters['PushManager.supportedContentEncodings:static'] = () => Object.freeze(R.E.Array.of('aes128gcm'));
  getters['Notification.permission:static'] = () => 'default';
  getters['Notification.maxActions:static'] = () => 2;
  Object.assign(constructors, {
    URL: args => {
      if (args.length < 1) throw new R.E.TypeError('URL constructor: At least 1 argument required, but only 0 passed');
      const [record, text] = parseURLRecord(args[0], args[1]);
      if (record === null) throw new R.E.TypeError('URL constructor: ' + text + ' is not a valid URL.');
      return newURL(record);
    },
    URLSearchParams: ([init]) => {
      if (init === undefined) return newParams([], null);
      if (init === null || (typeof init !== 'object' && typeof init !== 'function')) {
        const text = String(init);
        return newParams(parseQuery(text.startsWith('?') ? text.slice(1) : text), null);
      }
      if (typeof init[Symbol.iterator] !== 'function') return newParams(Object.keys(init).map(name => [name, String(init[name])]), null);
      return newParams([...init].map(pair => {
        const items = [...pair];
        if (items.length !== 2) throw new R.E.TypeError('URLSearchParams constructor: Expected 2 items in pair but got ' + items.length);
        return [String(items[0]), String(items[1])];
      }), null);
    },
    Event: ([type, init]) => { if (type === undefined) throw new R.E.TypeError('Event constructor: At least 1 argument required, but only 0 passed'); return eventInit(create('Event'), type, init); },
    CustomEvent: ([type, init]) => { if (type === undefined) throw new R.E.TypeError('CustomEvent constructor: At least 1 argument required, but only 0 passed'); return eventInit(create('CustomEvent'), type, init); },
    UIEvent: ([type, init]) => { if (type === undefined) throw new R.E.TypeError('UIEvent constructor: At least 1 argument required, but only 0 passed'); return eventInit(create('UIEvent'), type, init); },
    MouseEvent: ([type, init]) => { if (type === undefined) throw new R.E.TypeError('MouseEvent constructor: At least 1 argument required, but only 0 passed'); return eventInit(create('MouseEvent'), type, init); },
    KeyboardEvent: ([type, init]) => { if (type === undefined) throw new R.E.TypeError('KeyboardEvent constructor: At least 1 argument required, but only 0 passed'); return eventInit(create('KeyboardEvent'), type, init); },
    FocusEvent: ([type, init]) => { if (type === undefined) throw new R.E.TypeError('FocusEvent constructor: At least 1 argument required, but only 0 passed'); return eventInit(create('FocusEvent'), type, init); },
    HTMLImageElement: () => { const element = elementFor(R.api.singleton('document'), 'img'); return element; },
    Image: () => elementFor(R.api.singleton('document'), 'img'),
    IntersectionObserver: ([callback, options]) => {
      if (callback === undefined) throw new R.E.TypeError('IntersectionObserver constructor: At least 1 argument required, but only 0 passed');
      if (typeof callback !== 'function') throw new R.E.TypeError('IntersectionObserver constructor: Argument 1 is not callable.');
      const observer = create('IntersectionObserver');
      const brand = brandFor(observer);
      Object.assign(brand, { callback, targets: [] });
      Object.assign(brand.over, { root: options && options.root !== undefined ? options.root : null, rootMargin: '0px 0px 0px 0px', scrollMargin: '0px 0px 0px 0px', thresholds: Object.freeze(R.E.Array.of(0)) });
      return observer;
    },
    Audio: () => elementFor(R.api.singleton('document'), 'audio'),
    Option: () => elementFor(R.api.singleton('document'), 'option'),
    DOMException: ([message, name]) => {
      const error = create('DOMException');
      const kind = name === undefined ? 'Error' : String(name);
      const lines = (new R.E.Error().stack || '').split('\n').filter(line => line && !line.includes('dom.js') && !line.includes('host.js'));
      const stack = lines.length ? lines.join('\n') + '\n' : '';
      const loc = (lines[0] || '').match(/@(.*):(\d+):(\d+)$/);
      Object.assign(brandFor(error).over, {
        message: message === undefined ? '' : String(message),
        name: kind,
        code: domExceptionCodes[kind] || 0,
        stack,
        filename: loc ? loc[1] : '',
        lineNumber: loc ? Number(loc[2]) : 0,
        columnNumber: loc ? Number(loc[3]) : 0,
      });
      return error;
    },
    Blob: ([parts, options]) => blobFromParts('Blob', blobParts('Blob', parts), options && options.type),
    File: ([parts, name, options]) => {
      const file = blobFromParts('File', blobParts('File', parts), options && options.type);
      Object.assign(brandFor(file).over, { name: String(name), lastModified: options && options.lastModified !== undefined ? Number(options.lastModified) : Date.now(), webkitRelativePath: '' });
      return file;
    },
    Response: ([body, init]) => {
      const response = create('Response');
      const brand = brandFor(response);
      const headers = newHeaders(init && init.headers);
      if (body !== undefined && body !== null) {
        const raw = bytesOf(body);
        const blob = brandFor(body);
        brand.bytes = raw || (blob && blob.bytes) || utf8Encode(String(body));
        if (!raw && !(blob && blob.bytes) && !headerList(headers).some(([name]) => name === 'content-type')) headerList(headers).push(['content-type', 'text/plain;charset=UTF-8']);
      }
      const status = init && init.status !== undefined ? Number(init.status) : 200;
      Object.assign(brand.over, { headers, status, ok: status >= 200 && status < 300, statusText: init && init.statusText !== undefined ? String(init.statusText) : '', type: 'default', url: '', redirected: false, bodyUsed: false });
      return response;
    },
    Headers: ([init]) => newHeaders(init),
    TextEncoder: () => create('TextEncoder'),
    TextDecoder: ([label, options]) => {
      const encoding = R.host.encodingName(label === undefined ? 'utf-8' : String(label));
      if (encoding === '') throw new R.E.RangeError("TextDecoder constructor: The given encoding '" + String(label).trim() + "' is not supported.");
      const decoder = create('TextDecoder');
      Object.assign(brandFor(decoder).over, { encoding, fatal: Boolean(options && options.fatal), ignoreBOM: Boolean(options && options.ignoreBOM) });
      brandFor(decoder).state = { pending: [] };
      return decoder;
    },
    AbortController: () => {
      const controller = create('AbortController');
      brandFor(controller).over.signal = newSignal();
      return controller;
    },
  });
  const getSingleton = path => {
    if (path === 'window') return R.g;
    if (R.singletons[path] !== undefined) return R.singletons[path];
    const spec = (R.realmName === 'top' && R.shape.topSingletons[path]) || R.shape.singletons[path];
    if (!spec) return undefined;
    const object = create(spec.iface, spec.values);
    if (spec.iface === 'Storage') R.brands.get(object).area = path;
    const overrides = (R.profile.values || emptyObj)[path];
    if (overrides) { const brand = R.brands.get(object); for (const [name, value] of Object.entries(overrides)) brand.over[name] = value; }
    if (path === 'location' && R.profile.location) Object.assign(R.brands.get(object).over, R.profile.location);
    if (path === 'document' && R.profile.location) Object.assign(R.brands.get(object).over, { URL: R.profile.location.href, documentURI: R.profile.location.href });
    if (path === 'location' && R.frameURL) Object.assign(R.brands.get(object).over, locationFields(R.frameURL));
    if (path === 'document' && R.frameURL) Object.assign(R.brands.get(object).over, { URL: R.frameURL, documentURI: R.frameURL });
    if (path === 'performance') {
      const perfBrand = R.brands.get(object);
      perfBrand.performanceNow = R.host.performanceNow;
      perfBrand.timeOrigin = R.host.timeOrigin;
    }
    R.singletons[path] = object;
    if (path === 'document') {
      const doctype = create('DocumentType', { nodeType: { t: 'n', v: 10 }, nodeName: { t: 's', v: 'html' }, nodeValue: { t: 'null' }, textContent: { t: 'null' }, name: { t: 's', v: 'html' }, publicId: { t: 's', v: '' }, systemId: { t: 's', v: '' } });
      const root = elementFor(object, 'html');
      const head = elementFor(object, 'head');
      const body = elementFor(object, 'body');
      R.brands.get(doctype).document = object;
      R.brands.get(object).over.doctype = doctype;
      R.singletons['document.documentElement'] = root;
      R.singletons['document.head'] = head;
      R.singletons['document.body'] = body;
      insert(object, doctype, null);
      insert(object, root, null);
      insert(root, head, null);
      insert(root, body, null);
    }
    return object;
  };
  // doMouseInput 按官网可信指针与焦点动作派发事件序列，见 aistudio/waa/waa.md「5. 提示词、事件与受保护请求 / 事件语义」
  const doMouseInput = (nodes, rects, target, left, point, movement, blurred, focused, types) => {
    for (let i = 0; i < nodes.length; i++) brandFor(nodes[i]).rect = rects[i];
    const clientX = point[0], clientY = point[1];
    const timeStamp = R.host.inputNow();
    let screenX, screenY;
    for (let i = 0; i < types.length; i++) {
      const type = types[i];
      if (type === 'pointerdown') R.api.activate();
      if (!(R.listenerCounts[type] > 0)) continue;
      if (type === 'change') {
        const event = create('Event');
        const over = brandFor(event).over;
        over.type = type;
        over.isTrusted = true;
        over.bubbles = true;
        over.cancelable = false;
        over.composed = false;
        over.timeStamp = timeStamp;
        dispatch(blurred, event);
        continue;
      }
      const focus = type === 'focusin' || type === 'focusout';
      const out = type === 'pointerout' || type === 'mouseout';
      const overType = type === 'pointerover' || type === 'mouseover';
      const pointer = type.startsWith('pointer') || type === 'click';
      const pressed = type === 'pointerdown' || type === 'mousedown';
      const changed = pressed || type === 'pointerup' || type === 'mouseup' || type === 'click';
      const moved = type === 'pointermove' || type === 'mousemove';
      const event = create(focus ? 'FocusEvent' : pointer ? 'PointerEvent' : 'MouseEvent');
      const over = brandFor(event).over;
      over.type = type;
      over.isTrusted = true;
      over.bubbles = true;
      over.cancelable = !focus;
      over.composed = true;
      over.view = R.g;
      over.detail = !focus && type !== 'mouseover' && type !== 'mouseout' && (!pointer || type === 'click') ? 1 : 0;
      over.timeStamp = timeStamp;
      if (focus) {
        over.relatedTarget = type === 'focusout' ? focused : blurred;
      } else {
        if (screenX === undefined) {
          screenX = clientX + R.g.mozInnerScreenX;
          screenY = clientY + R.g.mozInnerScreenY;
        }
        over.relatedTarget = out ? target : overType ? left : null;
        over.button = pointer && !changed ? -1 : 0;
        over.buttons = pressed ? 1 : 0;
        over.clientX = clientX;
        over.clientY = clientY;
        over.screenX = screenX;
        over.screenY = screenY;
        over.movementX = moved ? movement[0] : 0;
        over.movementY = moved ? movement[1] : 0;
      }
      if (pointer) {
        over.pointerId = 0;
        over.pointerType = 'mouse';
        over.width = 1;
        over.height = 1;
        over.pressure = pressed ? 0.5 : 0;
        over.isPrimary = true;
        over.altitudeAngle = Math.PI / 2;
        over.azimuthAngle = 0;
      }
      dispatch(type === 'focusout' ? blurred : type === 'focusin' ? focused : out ? left : target, event);
    }
  };
  // doKeyInput 按官网 Ctrl+V 粘贴序列派发可信键盘、剪贴板与输入事件，见 aistudio/waa/waa.md「5. 提示词、事件与受保护请求 / 事件语义」
  const doKeyInput = (target, text, types) => {
    const timeStamp = R.host.inputNow();
    for (let i = 0; i < types.length; i++) {
      const entry = types[i];
      const colon = entry.indexOf(':');
      const type = colon >= 0 ? entry.slice(0, colon) : entry;
      const name = colon >= 0 ? entry.slice(colon + 1) : '';
      const key = name ? inputKeys[name] : undefined;
      if (key) {
        if (type === 'keydown' && !key.modifier) R.api.activate();
      } else if (type === 'input') {
        const isInput = R.host.isA(brandFor(target).iface, 'HTMLInputElement');
        const setter = isInput
          ? (R.inputValSetter || (R.inputValSetter = Object.getOwnPropertyDescriptor(getProto('HTMLInputElement'), 'value').set))
          : (R.textareaValSetter || (R.textareaValSetter = Object.getOwnPropertyDescriptor(getProto('HTMLTextAreaElement'), 'value').set));
        setter.call(target, text);
      }
      if (!(R.listenerCounts[type] > 0)) continue;
      const event = create(key ? 'KeyboardEvent' : type === 'paste' ? 'ClipboardEvent' : 'InputEvent');
      const over = brandFor(event).over;
      over.type = type;
      over.isTrusted = true;
      over.bubbles = true;
      over.cancelable = type !== 'input';
      over.composed = true;
      over.timeStamp = timeStamp;
      if (key) {
        over.view = R.g;
        over.detail = 0;
        over.key = name;
        over.code = key.code;
        over.keyCode = key.keyCode;
        over.which = key.keyCode;
        over.charCode = 0;
        over.location = key.location;
        over.ctrlKey = !(type === 'keyup' && name === 'Control');
        over.altKey = false;
        over.shiftKey = false;
        over.metaKey = false;
        over.repeat = false;
        over.isComposing = false;
      } else if (type === 'paste') {
        const data = create('DataTransfer');
        const dOver = brandFor(data).over;
        dOver.types = Object.freeze(R.E.Array.of('text/plain'));
        dOver.dropEffect = 'none';
        dOver.effectAllowed = 'uninitialized';
        over.clipboardData = data;
      } else {
        over.view = R.g;
        over.detail = 0;
        over.inputType = 'insertFromPaste';
        over.data = text;
        over.dataTransfer = null;
        over.isComposing = false;
      }
      dispatch(target, event);
    }
  };
  const captureIntrinsics = (E, g, host) => {
    E.Object = g.Object;
    E.Array = g.Array;
    E.ArrayProtoValues = host.arrayProtoValues ? host.arrayProtoValues(g) : g.Array.prototype.values;
    E.Date = g.Date;
    E.RegExp = g.RegExp;
    E.Error = g.Error;
    E.EvalError = g.EvalError;
    E.InternalError = g.InternalError;
    E.RangeError = g.RangeError;
    E.ReferenceError = g.ReferenceError;
    E.SyntaxError = g.SyntaxError;
    E.TypeError = g.TypeError;
    E.URIError = g.URIError;
    E.Promise = g.Promise;
    E.Uint8Array = g.Uint8Array;
    E.Uint8ClampedArray = g.Uint8ClampedArray;
    E.Int8Array = g.Int8Array;
    E.ArrayBuffer = g.ArrayBuffer;
    E.DataView = g.DataView;
    E.Map = g.Map;
    E.Set = g.Set;
    E.Proxy = g.Proxy;
    E.JSON = g.JSON;
    E.iterProto = Object.getPrototypeOf(Object.getPrototypeOf((new g.Array())[Symbol.iterator]()));
    return E;
  };
  const windowOwnSet = new Set(['queueMicrotask', 'atob', 'btoa', 'setTimeout', 'setInterval', 'clearTimeout', 'clearInterval', 'requestIdleCallback', 'cancelIdleCallback']);
  const eagerStdTop = new Set(['Function', 'Object', 'eval', 'globalThis', 'Array', 'Date', 'RegExp', 'Error', 'EvalError', 'InternalError', 'RangeError', 'ReferenceError', 'SyntaxError', 'TypeError', 'URIError', 'Promise', 'Uint8Array', 'Uint8ClampedArray', 'Int8Array', 'ArrayBuffer', 'DataView', 'Map', 'Set', 'Proxy', 'JSON']);
  const nonConfigStd = new Set(['undefined', 'NaN', 'Infinity']);
  // warmHelper 在顶层 VM 就绪后由宿主任务预热请求路径上的 32 个接口原型、默认值、祖先缓存与 7 个全局属性
  // 约束：该过程不推进 VM 时钟且保持全局键顺序不变；依据见 aistudio/waa/waa.md「4. Firefox 宿主与键顺序」
  const warmHelper = {
    warm: () => {
      for (const name of ['Event', 'UIEvent', 'MouseEvent', 'PointerEvent', 'FocusEvent', 'KeyboardEvent', 'InputEvent', 'ClipboardEvent', 'DataTransfer', 'EventTarget', 'Node', 'Element', 'HTMLElement', 'Document', 'HTMLDocument', 'HTMLTextAreaElement', 'HTMLInputElement', 'HTMLButtonElement', 'HTMLSpanElement', 'HTMLDivElement', 'HTMLFormElement', 'HTMLLIElement', 'HTMLHeadingElement', 'HTMLParagraphElement', 'SVGElement', 'SVGSVGElement', 'SVGGElement', 'SVGPathElement', 'DOMRect', 'DOMRectReadOnly', 'NodeList', 'HTMLCollection']) {
        getProto(name);
        void R.shape.defaults[name];
        R.host.isA(name, 'EventTarget');
      }
      for (const name of ['innerWidth', 'innerHeight', 'mozInnerScreenX', 'mozInnerScreenY', 'HTMLTextAreaElement', 'InputEvent', 'Event']) {
        void R.g[name];
      }
    },
  };
  // initShapeTables 在分片首次安装时补建形状表共享派生索引，一次性挂载 shape.interfaces.pi 的成对迭代方法并冻结 memberTables
  const initShapeTables = shape => {
    if (!shape.ifaceAliases) shape.ifaceAliases = Object.assign(Object.create(null), shape.interfaces.aliases || {});
    if (!shape.promiseSet) shape.promiseSet = new Set(shape.promises || []);
    if (!shape.promiseObj) {
      const m = Object.create(null);
      for (const p of shape.promiseSet) m[p] = true;
      shape.promiseObj = m;
    }
    if (!shape.protoSymbols) shape.protoSymbols = Object.create(null);
    if (!shape.attributeCache) shape.attributeCache = new Map();
    if (!piInstalled) {
      piInstalled = true;
      for (const iface of shape.interfaces.pi) {
        if (ES.has(iface)) continue;
        methods[iface + '.entries'] = brand => pairIterator(iface, brand, 'key+value');
        methods[iface + '.keys'] = brand => pairIterator(iface, brand, 'key');
        methods[iface + '.values'] = brand => pairIterator(iface, brand, 'value');
        methods[iface + '.forEach'] = function (brand, [callback, thisArg]) {
          if (typeof callback !== 'function') throw new R.E.TypeError(iface + '.forEach: Argument 1 is not callable.');
          for (let index = 0; index < pairsOf(iface, brand).length; index++) {
            const [key, value] = pairsOf(iface, brand)[index];
            callback.call(thisArg, value, key, this);
          }
        };
      }
      memberTables = { getters: memberTable(getters), methods: memberTable(methods), special: Object.create(null) };
      for (const key of Object.keys(getters)) memberTables.special[key.slice(key.indexOf('.') + 1)] = true;
    }
  };

  return function installDOM(g, shape, profile, host) {
    initShapeTables(shape);
    if (!shape.stdSet) {
      shape.stdSet = new Set(host.stdClassNames ? host.stdClassNames(g) : []);
      shape.stdSet.add('globalThis');
    }
    // framePhase（[0, frameMs) 随机相位，ms）与 userActivation（5000 ms 瞬时激活）由顶层 Realm 与其 iframe 共享
    // 其余表与状态按 Realm 独立隔离
    const realmName = host.realm;
    const topRealm = host.topRealm || null;
    const frameMs = profile.frameRate > 0 ? 1000 / profile.frameRate : 1000 / 60;
    const framePhase = topRealm && topRealm.framePhase !== undefined ? topRealm.framePhase : Math.floor(Math.random() * frameMs * 100) / 100;
    const userActivation = topRealm ? topRealm.userActivation : { at: null };
    const E = {
      Object: g.Object,
      Array: g.Array,
      ArrayProtoValues: host.arrayProtoValues ? host.arrayProtoValues(g) : g.Array.prototype.values,
    };
    const realm = {
      g,
      shape,
      profile,
      host,
      E,
      hostGlobals: host.globals || emptyObj,
      brands: host.brands,
      listenerCounts: host.listenerCounts || Object.create(null),
      realmName,
      topRealm,
      closureName: host.closureName || 'closure_lm_0',
      frameMs,
      framePhase,
      userActivation,
      frameURL: realmName === 'frame' ? 'about:blank' : '',
      protos: Object.create(null),
      ctors: Object.create(null),
      singletons: Object.create(null),
      getterCache: null,
      ownDescriptors: null,
      iteratorProtos: null,
      iteratorStates: null,
      animationCallbacks: null,
      animationHandle: 0,
      animationFrameTime: -Infinity,
      reporting: false,
      inputValSetter: null,
      textareaValSetter: null,
      webidlDispatch: null,
      api: null,
    };
    realm.webidlDispatch = [
      (a, b, c, d, e) => { const p = R; R = realm; try { return dispatchGet(a, b, c, d, e); } finally { R = p; } },
      (a, b, c, d, e) => { const p = R; R = realm; try { return dispatchSet(a, b, c, d, e); } finally { R = p; } },
      (a, b, c, d, e, f, h) => { const p = R; R = realm; try { return dispatchMethod(a, b, c, d, e, f, h); } finally { R = p; } },
      (a, b) => { const p = R; R = realm; try { return dispatchStaticGet(a, b); } finally { R = p; } },
      (a, b, c, d, e, f) => { const p = R; R = realm; try { return dispatchStaticMethod(a, b, c, d, e, f); } finally { R = p; } },
      (a, b, c, d, e) => { const p = R; R = realm; try { return dispatchCtor(a, b, c, d, e); } finally { R = p; } },
      (a, b) => { const p = R; R = realm; try { return dispatchDecode(a, b); } finally { R = p; } },
    ];
    const prev = R;
    R = realm;
    try {
      const realmShape = shape[realmName];
      const profileWindow = profile.window || emptyObj;
      const windowBrand = { iface: 'Window', values: realmShape.windowValues, over: Object.create(null), cache: null, children: null, parent: null, attrs: null, listeners: null, realm: null };
      for (const [name, value] of Object.entries(profileWindow)) windowBrand.over[name] = value;
      if (realmName === 'frame') {
        windowBrand.navigate = address => {
          const p = R; R = realm;
          try {
            R.frameURL = address;
            if (R.singletons.location) Object.assign(R.brands.get(R.singletons.location).over, locationFields(address));
            if (R.singletons.document) Object.assign(R.brands.get(R.singletons.document).over, { URL: address, documentURI: address });
          } finally { R = p; }
        };
      }
      realm.brands.set(g, windowBrand);
      // 按 Firefox Window 原型链组装：g -> Window.prototype -> WindowProperties -> EventTarget.prototype
      // 依据见 aistudio/waa/waa.md「4. Firefox 宿主与键顺序 / Window 与全局属性」
      const windowProperties = E.Object.create(getProto('EventTarget'));
      const windowPropertiesLevel = realmShape.chain.find(level => level.name === 'WindowProperties');
      if (windowPropertiesLevel) for (const entry of windowPropertiesLevel.own) installEntry(windowProperties, 'WindowProperties', entry, null);
      const windowProto = getProto('Window');
      Object.setPrototypeOf(windowProto, windowProperties);
      Object.setPrototypeOf(g, windowProto);

      let globalEntries = realmShape.global;
      let frameLazySet = null;
      if (realmShape.freshKeys && realmShape.freshKeys.length) {
        if (!realmShape.sortedGlobal) {
          const rank = new Map(realmShape.freshKeys.map((name, index) => [name, index]));
          const fallback = realmShape.freshKeys.length;
          realmShape.sortedGlobal = realmShape.global.slice().sort((a, b) => (rank.get(a.n) ?? fallback) - (rank.get(b.n) ?? fallback));
        }
        globalEntries = realmShape.sortedGlobal;
        if (realmName === 'frame') {
          if (!realmShape.frameLazySet) {
            const split = realmShape.freshKeys.indexOf('Function');
            realmShape.frameLazySet = split > 0 ? new Set(realmShape.freshKeys.slice(0, split)) : null;
          }
          frameLazySet = realmShape.frameLazySet;
        }
      }

      const pageGlobals = profile.globals || emptyObj;
      let lazyResolved = null;
      let lazyMap = null;
      let stdLazySet = null;
      let resolvedTop = null;
      let topLazyKeys = null;
      let lazyDelete = null;

      // 按 Realm 类型与引擎能力安装全局属性（topPlan/framePlan 按分片缓存一次）：
      // - top：可配置非热标准类与可配置接口/访问器/方法/命名空间进 lazyMap 延后物化，其余（含 eagerStdTop、windowOwnSet、profile.globals）立即定义
      // - frame：以 freshKeys 中 'Function' 为界，之前归惰性（windowOwnSet 先存描述符至 lazyResolved 并列入 lazyDelete），其后立即定义
      // - else：无 resolveStandard 能力时的全量重建回退路径，删除形状表外多余可配置全局键（保留 __waa* 前缀）
      // 依据见 aistudio/waa/waa.md「4. Firefox 宿主与键顺序 / 惰性全局名称与内建键顺序」
      if (realmName === 'top' && host.resolveStandard) {
        if (!realmShape.topPlan) {
          const planLazyMap = new Map();
          const planStdLazy = new Set();
          const planLazyKeys = [];
          const planEager = [];
          for (const entry of globalEntries) {
            const rawName = entry.n;
            if (isDigits(rawName) || nonConfigStd.has(rawName)) continue;
            const key = keyOf(rawName);
            if (key === undefined) continue;
            const flags = entry.f || '';
            const isStd = shape.stdSet.has(rawName);
            if (isStd && !eagerStdTop.has(rawName) && has(flags, 'c')) {
              planLazyMap.set(rawName, entry);
              planStdLazy.add(rawName);
              planLazyKeys.push(rawName);
              continue;
            }
            if (!isStd && !windowOwnSet.has(rawName) && has(flags, 'c') && (entry.k === 'i' || entry.k === 'a' || entry.k === 'm' || (entry.k === 'v' && shape.namespaces[rawName]))) {
              planLazyMap.set(rawName, entry);
              planLazyKeys.push(rawName);
              continue;
            }
            planEager.push(entry);
          }
          realmShape.topPlan = { lazyMap: planLazyMap, stdLazy: planStdLazy, lazyKeys: planLazyKeys, eager: planEager };
        }
        const plan = realmShape.topPlan;
        lazyMap = plan.lazyMap;
        stdLazySet = plan.stdLazy;
        topLazyKeys = plan.lazyKeys;
        host.resolveStandard(g, 'undefined');
        host.resolveStandard(g, 'NaN');
        host.resolveStandard(g, 'Infinity');
        host.resolveStandard(g, 'Object');
        host.resolveStandard(g, 'eval');
        host.resolveStandard(g, 'globalThis');
        const hasPageGlobals = Object.keys(pageGlobals).length > 0;
        for (let i = 0; i < plan.eager.length; i++) {
          const entry = plan.eager[i];
          const name = remapName(entry.n);
          const key = keyOf(name);
          if (shape.stdSet.has(entry.n)) {
            host.resolveStandard(g, entry.n);
            continue;
          }
          const previous = host.hasOwn(g, key) ? Object.getOwnPropertyDescriptor(g, key) : undefined;
          if (previous && !previous.configurable) continue;
          if (previous) delete g[key];
          const descriptor = buildGlobal(entry, previous);
          if (descriptor) define(g, key, descriptor);
        }
        if (hasPageGlobals) {
          for (const name of Object.keys(pageGlobals)) {
            const spec = lazyMap.get(name);
            if (spec) {
              (resolvedTop || (resolvedTop = new Set())).add(name);
              const descriptor = buildGlobal(spec, undefined);
              if (descriptor) define(g, keyOf(name), descriptor);
            }
          }
        }
      } else if (realmName === 'frame' && frameLazySet && host.resolveStandard) {
        lazyResolved = new Map();
        lazyDelete = [];
        if (!realmShape.framePlan) {
          const planLazyMap = new Map();
          const planStdLazy = new Set();
          const planLazyOwn = [];
          const planEager = [];
          for (const entry of globalEntries) {
            const rawName = entry.n;
            if (isDigits(rawName) || nonConfigStd.has(rawName)) continue;
            const key = keyOf(rawName);
            if (key === undefined) continue;
            if (frameLazySet.has(rawName)) {
              if (windowOwnSet.has(rawName)) {
                planLazyOwn.push(entry);
              } else if (shape.stdSet.has(rawName)) {
                planStdLazy.add(rawName);
                planLazyMap.set(rawName, entry);
              } else {
                planLazyMap.set(rawName, entry);
              }
              continue;
            }
            planEager.push(entry);
          }
          for (const name of frameLazySet) {
            if (shape.stdSet.has(name) && !planStdLazy.has(name)) {
              planStdLazy.add(name);
            }
          }
          realmShape.framePlan = { lazyMap: planLazyMap, stdLazy: planStdLazy, lazyOwn: planLazyOwn, eager: planEager };
        }
        const plan = realmShape.framePlan;
        lazyMap = plan.lazyMap;
        stdLazySet = plan.stdLazy;
        host.resolveStandard(g, 'Object');
        host.resolveStandard(g, 'eval');
        for (let i = 0; i < plan.lazyOwn.length; i++) {
          const entry = plan.lazyOwn[i];
          const name = entry.n;
          const previous = Object.getOwnPropertyDescriptor(g, name);
          const descriptor = buildGlobal(entry, previous);
          if (descriptor) lazyResolved.set(name, descriptor);
          lazyDelete.push(name);
        }
        for (let i = 0; i < plan.eager.length; i++) {
          const entry = plan.eager[i];
          const name = entry.n;
          const key = keyOf(name);
          if (shape.stdSet.has(name)) {
            host.resolveStandard(g, name);
            continue;
          }
          const previous = host.hasOwn(g, key) ? Object.getOwnPropertyDescriptor(g, key) : undefined;
          if (previous && !previous.configurable) continue;
          if (previous) delete g[key];
          const descriptor = buildGlobal(entry, previous);
          if (descriptor) define(g, key, descriptor);
        }
      } else {
        const existing = Object.create(null);
        for (const key of Reflect.ownKeys(g)) existing[typeof key === 'symbol' ? '@@' + key.description.replace(/^Symbol\./, '') : key] = Object.getOwnPropertyDescriptor(g, key);
        const keep = Object.create(null);
        lazyResolved = new Map();
        lazyMap = new Map();
        lazyDelete = [];
        for (const entry of globalEntries) {
          const name = remapName(entry.n);
          if (isDigits(name) || nonConfigStd.has(name)) continue;
          const key = keyOf(name);
          if (key === undefined) continue;
          const previous = existing[name];
          keep[name] = true;
          if (previous && !previous.configurable) continue;
          if (previous) delete g[key];
          const descriptor = buildGlobal(entry, previous);
          if (descriptor) define(g, key, descriptor);
        }
        for (const name of Object.keys(existing)) {
          if (keep[name] || name.startsWith('__waa') || !existing[name].configurable) continue;
          delete g[keyOf(name)];
        }
      }

      // captureIntrinsics 须在全局属性安装后执行；frame 中因此物化的标准类随后由 smhost.js 保存描述符并删回惰性态
      captureIntrinsics(E, g, host);

      const api = {
        realm: realmName,
        create: (iface, values) => withRealm(realm, create, iface, values),
        brandOf: object => realm.brands.get(object),
        singleton: path => withRealm(realm, getSingleton, path),
        stableSingleton: path => !path.startsWith('document.') || realm.singletons.document !== undefined,
        ctor: name => withRealm(realm, getCtor, name),
        proto: name => withRealm(realm, getProto, name),
        buildGlobal: spec => withRealm(realm, buildGlobal, spec, undefined),
        lazyResolved,
        lazyMap,
        stdLazySet,
        resolvedTop,
        topLazyKeys,
        lazyDelete,
        pageOrigin: () => withRealm(realm, pageOrigin),
        baseURI: () => { const p = R; R = realm; try { return documentBaseURI(getSingleton('document')); } finally { R = p; } },
        userActivation,
        framePhase,
        activate: () => { realm.userActivation.at = realm.host.timeOrigin + realm.host.performanceNow(); },
        mouseInput: (a, b, c, d, e, f, h, i, j) => { const p = R; R = realm; try { return doMouseInput(a, b, c, d, e, f, h, i, j); } finally { R = p; } },
        keyInput: (a, b, c) => { const p = R; R = realm; try { return doKeyInput(a, b, c); } finally { R = p; } },
        reportException: error => withRealm(realm, reportException, error),
        reportRejection: (a, b, c) => withRealm(realm, reportRejection, a, b, c),
        idleDeadline: (didTimeout, remaining) => {
          const p = R; R = realm;
          try {
            const deadline = create('IdleDeadline');
            brandFor(deadline).over.didTimeout = didTimeout;
            brandFor(deadline).remaining = remaining;
            return deadline;
          } finally { R = p; }
        },
        warm: () => withRealm(realm, warmHelper.warm),
      };
      realm.api = api;
      windowBrand.realm = api;
      host.onInstalled && host.onInstalled(api);
      return api;
    } finally {
      R = prev;
    }
  };
})()
