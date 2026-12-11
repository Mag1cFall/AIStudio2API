// smhost.js 为单个 Realm 组装宿主安装脚本所需的 input，桥接计时器、任务队列、品牌检查、惰性全局与无状态原生函数
// 共享边界：外层逻辑在分片锚点 Realm 内编译一次跨账户复用；同 VM 的顶层与 iframe 共用 shared；各 Realm 持有独立全局与计时器
// 依据见 aistudio/waa/waa.md「3. 解释器、VM 与 Realm / Realm」与「4. Firefox 宿主与键顺序」
(() => {
  'use strict';
  const defineProperty = Object.defineProperty;
  const getOwnPropertyDescriptor = Object.getOwnPropertyDescriptor;
  const getOwnPropertyNames = Object.getOwnPropertyNames;
  const hasOwn = Object.prototype.hasOwnProperty;
  const apply = Reflect.apply;
  const parseJSON = JSON.parse;
  const mathFloor = Math.floor;
  const mathTrunc = Math.trunc;
  const arrayBufferTransfer = ArrayBuffer.prototype.transfer;
  const arrayBufferDetached = getOwnPropertyDescriptor(ArrayBuffer.prototype, 'detached').get;
  // Firefox 159 iframe 惰性全局名的联动解析组，组内顺序决定属性追加到全局对象末尾的先后
  // 依据见 aistudio/waa/waa.md「4. Firefox 宿主与键顺序 / 惰性全局名称与内建键顺序」
  const aliases = { Image: 'HTMLImageElement', Audio: 'HTMLAudioElement', Option: 'HTMLOptionElement' };
  const factories = { HTMLImageElement: 'Image', HTMLAudioElement: 'Audio', HTMLOptionElement: 'Option' };
  const numberNames = ['isNaN', 'isFinite', 'parseInt', 'parseFloat', 'NaN', 'Infinity', 'Number'];
  const stringNames = ['escape', 'unescape', 'decodeURI', 'encodeURI', 'decodeURIComponent', 'encodeURIComponent', 'String'];
  const errorDependents = new Set(['InternalError', 'AggregateError', 'EvalError', 'RangeError', 'ReferenceError', 'SuppressedError', 'SyntaxError', 'TypeError', 'URIError', 'WebAssembly']);

  const toInteger = value => {
    const number = +value;
    return number !== number ? 0 : mathTrunc(number);
  };
  const record = text => text === null ? null : parseJSON(text);
  // orderKeys 从首个偏离 names 顺序的位置起删除并重定义可配置自有键，将其按目标顺序移至末尾
  // 不可配置键（如 undefined、NaN、Infinity）保持原位；依据见 aistudio/waa/waa.md「4. Firefox 宿主与键顺序 / 惰性全局名称与内建键顺序」
  const orderKeys = (object, names) => {
    const wanted = new Set(names);
    const current = getOwnPropertyNames(object).filter(name => wanted.has(name));
    const desired = names.filter(name => current.includes(name));
    let first = 0;
    while (first < desired.length && current[first] === desired[first]) first++;
    for (let index = first; index < desired.length; index++) {
      const name = desired[index];
      const descriptor = getOwnPropertyDescriptor(object, name);
      if (!descriptor || !descriptor.configurable) continue;
      delete object[name];
      defineProperty(object, name, descriptor);
    }
  };
  // isAShared 判断 iface 是否为 target 或其子接口，按需将祖先集合缓存于分片共享的只增表 shape.ancestors
  const isAShared = (shape, iface, target) => {
    const a = typeof iface === 'string' ? iface : String(iface);
    const b = typeof target === 'string' ? target : String(target);
    if (a === b) return true;
    const ancestors = shape.ancestors;
    let set = ancestors[a];
    if (set === undefined) {
      const parents = shape.interfaces.parents;
      set = new Set([a]);
      for (let current = parents[a]; current; current = parents[current]) set.add(current);
      ancestors[a] = set;
    }
    return set.has(b);
  };

  // getWrappedNatives 为同分片共享的 natives 构造一次无状态包装原型对象，供各 VM 以 baseNatives -> vmBase -> input 三层原型链复用
  const wrappedCache = new WeakMap();
  const getWrappedNatives = natives => {
    let base = wrappedCache.get(natives);
    if (base) return base;
    base = {
      incumbent: natives.incumbent,
      kindOf: natives.kindOf,
      resolveStandard: natives.resolveStandard,
      stdClassNames: natives.stdClassNames,
      arrayProtoValues: natives.arrayProtoValues,
      hasOwn: natives.hasOwn,
      setNonLive: natives.setNonLive,
      hasProtoSpec: natives.hasProtoSpec,
      registerProtoSpec: natives.registerProtoSpec,
      newLazyProto: natives.newLazyProto,
      setLazyProtoCtor: natives.setLazyProtoCtor,
      makeWebIDLGetter: natives.makeWebIDLGetter,
      makeWebIDLSetter: natives.makeWebIDLSetter,
      makeWebIDLMethod: natives.makeWebIDLMethod,
      makeWebIDLCtor: natives.makeWebIDLCtor,
      makeRealmFn: natives.makeRealmFn,
      transferBuffer: (buffer, length) => apply(arrayBufferTransfer, buffer, [length]),
      bufferDetached: buffer => apply(arrayBufferDetached, buffer, []),
      throwLocation: natives.throwLocation,
      callListener: natives.callListener,
      microtaskCheckpoint: natives.microtaskCheckpoint,
      digest: (name, data) => natives.digest(String(name), data),
      encodingName: label => natives.encodingName(String(label)),
      parseURL: (text, baseURL) => record(natives.parseURL(String(text), baseURL === undefined ? undefined : String(baseURL))),
      updateURL: (href, field, value) => record(natives.updateURL(String(href), String(field), String(value))),
      randomUUID: () => natives.randomUUID(),
      randomBytes: size => natives.randomBytes(toInteger(size)),
      decodeText: (name, data, fatal) => natives.decodeText(String(name), data, Boolean(fatal)),
      decodeDataImage: address => parseJSON(natives.decodeDataImage(String(address))),
      decodeBlobImage: (data, mime) => parseJSON(natives.decodeBlobImage(data, String(mime))),
      orderKeys,
    };
    wrappedCache.set(natives, base);
    return base;
  };

  // shared.tasks 由同 VM 的顶层与全部 iframe Realm 共用自增任务 ID；lastDispatchSt 供 Go 侧在回调抛错时定位所属 Realm 的异常报告器
  const scheduleTask = (st, delay, fn) => {
    const shared = st.shared;
    const id = ++shared.nextTask;
    shared.tasks.set(id, { fn, st });
    st.vmNatives.schedule(delay, id);
    return id;
  };
  const cancelTask = (st, id) => {
    if (!st.shared.tasks.delete(id)) return;
    st.vmNatives.cancel(id);
  };
  const dispatchTask = (shared, id, argument) => {
    const entry = shared.tasks.get(id);
    if (entry === undefined) return;
    shared.tasks.delete(id);
    shared.lastDispatchSt = entry.st;
    entry.fn(argument);
    shared.lastDispatchSt = null;
  };
  // startTimer 按 Firefox 规则启动 setTimeout 或 setInterval，delay 单位为 ms
  // 约束：
  // - 负延迟钳至 0；setInterval 或嵌套第 5 层起（st.nesting >= 4）将小于 4 ms 的延迟钳至 4 ms
  // - 开启 trustedTypes 时非函数回调仅接受已登记的 TrustedScript，其余抛出 CSP TypeError
  // - 计时器 ID 按 Realm 独立递增，回调执行时 this 固定为本 Realm 全局对象
  // 依据见 aistudio/waa/waa.md「4. Firefox 宿主与键顺序 / Realm 基础能力」
  const startTimer = (st, handler, delayValue, args, repeat) => {
    const callable = typeof handler === 'function';
    let source = '';
    if (!callable) {
      const trusted = handler !== null && typeof handler === 'object' ? st.shared.registry.trusted.get(handler) : undefined;
      if (trusted === undefined && st.trustedTypes) {
        throw new st.g.TypeError('Window.' + (repeat ? 'setInterval' : 'setTimeout') + ': Sink type mismatch violation blocked by CSP');
      }
      source = trusted === undefined ? String(handler) : trusted;
    }
    const id = ++st.nextTimer;
    let delay = toInteger(delayValue);
    if (delay < 0) delay = 0;
    if ((repeat || st.nesting >= 4) && delay < 4) delay = 4;
    const level = st.nesting + 1;
    const active = st.active || (st.active = new Map());
    const fire = () => {
      if (!active.has(id)) return;
      if (repeat) active.set(id, scheduleTask(st, delay, fire));
      else active.delete(id);
      const previous = st.nesting;
      st.nesting = level;
      try {
        if (callable) apply(handler, st.g, args);
        else st.indirectEval(source);
      } finally {
        st.nesting = previous;
      }
    };
    active.set(id, scheduleTask(st, delay, fire));
    return id;
  };
  const clearTimer = (st, id) => {
    if (!st.active) return;
    const key = toInteger(id);
    const taskID = st.active.get(key);
    if (taskID !== undefined) {
      st.active.delete(key);
      cancelTask(st, taskID);
    }
  };

  // hasFrameLazy 判断 iframe 惰性全局名是否尚未物化（引擎已自动定义为自有属性的视为已物化）
  const hasFrameLazy = (st, natives, name) => {
    if (st.lazy && st.lazy.has(name)) return true;
    if (st.resolved && st.resolved.has(name)) return false;
    if (natives.hasOwn && natives.hasOwn(st.g, name)) return false;
    return Boolean((st.stdLazy && st.stdLazy.has(name)) || (st.lazyMap && st.lazyMap.has(name)));
  };
  // resolveFrame 在首次访问时按 Firefox 159 分组规则物化 iframe 惰性全局名，并追加关联标准属性与工厂函数
  // 约束：解析路径不能使用正则，否则会提前触发引擎物化 Array 并改变全局键顺序
  // 依据见 aistudio/waa/waa.md「4. Firefox 宿主与键顺序 / 惰性全局名称与内建键顺序」
  const resolveFrame = (st, natives, name) => {
    if (!hasFrameLazy(st, natives, name)) return false;
    const defineOne = key => {
      if (st.lazy && st.lazy.has(key)) {
        const descriptor = st.lazy.get(key);
        st.lazy.delete(key);
        if (descriptor !== undefined) defineProperty(st.g, key, descriptor);
        return;
      }
      if (st.resolved && st.resolved.has(key)) return;
      if (natives.hasOwn && natives.hasOwn(st.g, key)) {
        (st.resolved || (st.resolved = new Set())).add(key);
        return;
      }
      if (st.stdLazy && st.stdLazy.has(key)) {
        (st.resolved || (st.resolved = new Set())).add(key);
        if (natives.resolveStandard(st.g, key)) return;
      }
      if (st.lazyMap && st.lazyMap.has(key)) {
        const spec = st.lazyMap.get(key);
        (st.resolved || (st.resolved = new Set())).add(key);
        const descriptor = st.api.buildGlobal(spec);
        if (descriptor) defineProperty(st.g, key, descriptor);
      }
    };
    if (aliases[name]) name = aliases[name];
    if (numberNames.includes(name)) {
      for (const key of numberNames) defineOne(key);
    } else if (stringNames.includes(name)) {
      for (const key of stringNames) defineOne(key);
    } else {
      if (errorDependents.has(name)) resolveFrame(st, natives, 'Error');
      defineOne(name);
      if (factories[name]) defineOne(factories[name]);
    }
    return true;
  };
  // enumerateFrame 返回 iframe 尚未物化的惰性全局名（按 frame.freshKeys 表序）
  // 全量枚举（!enumerableOnly）时按 Firefox 行为立即触发 globalThis 解析，使其转入已定义区段
  // 依据见 aistudio/waa/waa.md「4. Firefox 宿主与键顺序 / 惰性全局名称与内建键顺序」
  const enumerateFrame = (st, natives, names, enumerableOnly) => {
    const hasOwnGlobal = natives.hasOwn;
    if (enumerableOnly) {
      return names.filter(name => {
        if (st.lazy.has(name)) return st.lazy.get(name).enumerable;
        if (st.resolved && st.resolved.has(name)) return false;
        if (hasOwnGlobal && hasOwnGlobal(st.g, name)) return false;
        const spec = st.lazyMap.get(name);
        return Boolean(spec && spec.f && spec.f.indexOf('e') >= 0);
      });
    }
    const result = names.filter(name => {
      if (name === 'undefined') return !(hasOwnGlobal && hasOwnGlobal(st.g, name));
      if (st.lazy.has(name)) return true;
      if (st.resolved && st.resolved.has(name)) return false;
      if (hasOwnGlobal && hasOwnGlobal(st.g, name)) return false;
      return Boolean((st.stdLazy && st.stdLazy.has(name)) || st.lazyMap.has(name));
    });
    resolveFrame(st, natives, 'globalThis');
    return result;
  };
  // resolveTop 按需物化顶层 Window 惰性全局名，并将本 VM 随机 closureName 映射回形状表占位名 closure_lm_0
  const resolveTop = (st, natives, name) => {
    if (st.resolved && st.resolved.has(name)) return false;
    const closureName = st.shared.closureName;
    const raw = name === closureName ? 'closure_lm_0' : (name === 'closure_lm_0' && closureName !== 'closure_lm_0' ? '' : name);
    const spec = st.lazyMap.get(raw);
    if (spec === undefined) return false;
    (st.resolved || (st.resolved = new Set())).add(name);
    if (st.stdLazy && st.stdLazy.has(raw) && natives.resolveStandard(st.g, name)) {
      return true;
    }
    const descriptor = st.api.buildGlobal(spec);
    if (!descriptor) return false;
    defineProperty(st.g, name, descriptor);
    return true;
  };
  // enumerateTop 按官网采集顺序输出顶层全局键：先列连续数字帧索引（0..N-1），再按 baseTopOrder 输出未物化与已物化键
  // 依据见 aistudio/waa/waa.md「4. Firefox 宿主与键顺序 / Window 与全局属性」
  const enumerateTop = (st, baseTopOrder, enumerableOnly) => {
    const g = st.g;
    const closureName = st.shared.closureName;
    const resolved = st.resolved;
    const lazyMap = st.lazyMap;
    const result = [];
    for (let index = 0; hasOwn.call(g, String(index)); index++) result.push(String(index));
    for (let index = 0; index < baseTopOrder.length; index++) {
      const raw = baseTopOrder[index];
      const name = raw === 'closure_lm_0' ? closureName : raw;
      const spec = (!resolved || !resolved.has(name)) ? lazyMap.get(raw) : undefined;
      if (spec !== undefined) {
        if (!enumerableOnly || (spec.f && spec.f.indexOf('e') >= 0)) result.push(name);
      } else if (hasOwn.call(g, name)) {
        if (!enumerableOnly) {
          result.push(name);
        } else {
          const descriptor = getOwnPropertyDescriptor(g, name);
          if (descriptor && descriptor.enumerable) result.push(name);
        }
      }
    }
    return result;
  };

  // trackRejection 与 notifyRejections 维护同 VM 跨 Realm 共享的 Promise 拒绝队列，在每次任务结束后由 Go 侧 AfterTask 排空
  // 同一检查点内先拒绝后捕获的 Promise 直接从 pending 抵消；已派发 unhandledrejection 后再捕获的排入 handled 派发 rejectionhandled
  const trackRejection = (queue, promise, handled, global) => {
    if (!handled) {
      queue.pending.push({ promise, global });
      return;
    }
    const index = queue.pending.findIndex(item => item.promise === promise);
    if (index >= 0) {
      queue.pending.splice(index, 1);
      return;
    }
    const item = queue.notified.get(promise);
    if (item) {
      queue.notified.delete(promise);
      queue.handled.push(item);
    }
  };
  const notifyRejections = (shared, natives) => {
    const queue = shared.rejections;
    while (queue.pending.length || queue.handled.length) {
      const pending = queue.pending;
      const handled = queue.handled;
      queue.pending = [];
      queue.handled = [];
      for (const item of pending) {
        queue.notified.set(item.promise, item);
        try { shared.notifiers.get(item.global)('unhandledrejection', item.promise, natives.promiseResult(item.promise)); } catch (error) {}
      }
      for (const item of handled) {
        try { shared.notifiers.get(item.global)('rejectionhandled', item.promise, natives.promiseResult(item.promise)); } catch (error) {}
      }
    }
  };

  return function buildHost(g, natives, vmNatives, installDOM, install, config, shared, shardShape) {
    const now = natives.now;
    const taskStarted = natives.taskStarted;
    const webidlSource = natives.webidlSource;
    // 顶层 Realm 首次调用时创建同 VM 共享状态 shared（iframe 复用）
    if (!shared) {
      const shape = shardShape;
      const registry = { native: new WeakMap(), trusted: new WeakMap() };
      const brands = new WeakMap();
      const baseNatives = getWrappedNatives(natives);
      const vmBase = Object.create(baseNatives);
      vmBase.markNative = (fn, source) => {
        if (fn !== null && (typeof fn === 'object' || typeof fn === 'function')) registry.native.set(fn, String(source));
        return fn;
      };
      vmBase.nativeSource = object => {
        if (object === null || (typeof object !== 'object' && typeof object !== 'function')) return undefined;
        const built = webidlSource(object);
        return built !== undefined ? built : registry.native.get(object);
      };
      vmBase.trust = (object, text) => {
        if (object !== null && (typeof object === 'object' || typeof object === 'function')) registry.trusted.set(object, String(text));
      };
      vmBase.installDOM = installDOM;
      vmBase.shape = shape;
      vmBase.closureName = config.closureName || 'closure_lm_0';
      vmBase.brands = brands;
      vmBase.listenerCounts = Object.create(null);
      vmBase.isA = (iface, target) => isAShared(shape, iface, target);
      vmBase.storage = {};
      vmBase.blobURLs = new Map();
      if (vmNatives.createIframeWindow) vmBase.createIframeWindow = () => vmNatives.createIframeWindow();
      shared = {
        registry,
        shape,
        closureName: vmBase.closureName,
        brands,
        storage: vmBase.storage,
        blobURLs: vmBase.blobURLs,
        topAPI: null,
        notifiers: new WeakMap(),
        reporters: new WeakMap(),
        listenerCounts: vmBase.listenerCounts,
        rejections: { pending: [], handled: [], notified: new Map() },
        tasks: new Map(),
        nextTask: 0,
        lastDispatchSt: null,
        vmBase,
      };
    }
    const realmName = config.realm;
    const started = config.started;
    const st = {
      g,
      shared,
      vmNatives,
      trustedTypes: Boolean(config.trustedTypes),
      indirectEval: g.eval,
      api: null,
      active: null,
      nextTimer: 0,
      nesting: 0,
      lazy: null,
      lazyMap: null,
      stdLazy: null,
      resolved: null,
    };
    const brands = shared.brands;
    const shape = shared.shape;
    const input = Object.create(shared.vmBase);
    input.realm = realmName;
    // 在目标 Realm 解析 profileJSON，使 navigator.languages 等覆盖数组与对象归属目标 Realm 而非锚点 Realm
    input.profile = g.JSON.parse(config.profileJSON);
    // 时间源（单位均为 ms）：timeOrigin 为 Realm 起点 Unix 毫秒，performanceNow 为 VM 相对整数毫秒
    // inputNow 取当前输入任务开始时刻（用于可信事件 timeStamp），preciseNow 保留 3 位小数毫秒供 50 ms 空闲周期计算
    // 依据见 aistudio/waa/waa.md「3. 解释器、VM 与 Realm / 事件循环」与「4. Firefox 宿主与键顺序 / Realm 基础能力」
    input.timeOrigin = config.timeOrigin;
    if (natives.setRealmClock) natives.setRealmClock(g, started);
    input.performanceNow = () => mathFloor(now() - started);
    input.inputNow = () => mathFloor(taskStarted() - started);
    input.preciseNow = () => mathFloor((now() - started) * 1000) / 1000;
    input.timers = {
      setTimeout: (callback, delay, ...args) => startTimer(st, callback, delay, args, false),
      setInterval: (callback, delay, ...args) => startTimer(st, callback, delay, args, true),
      clear: id => clearTimer(st, id),
    };
    // brandCheck 执行 WebIDL 品牌检查：this 为 null/undefined 时绑定到本 Realm 全局对象 g，
    // 通过同 VM 共享 brands 表与祖先链校验跨 Realm 对象；依据见 aistudio/waa/waa.md「4. Firefox 宿主与键顺序 / 接口对象与品牌检查」
    input.brandCheck = (self, iface) => {
      if (self === undefined || self === null) self = g;
      if (typeof self !== 'object' && typeof self !== 'function') return null;
      const brand = brands.get(self);
      if (!brand) return null;
      const bi = brand.iface;
      if (bi === iface) return brand;
      if (bi !== undefined && isAShared(shape, bi, iface)) return brand;
      return null;
    };
    input.queueTask = (delay, callback) => {
      const wait = +delay;
      return scheduleTask(st, wait > 0 ? wait : 0, () => { callback(); });
    };
    input.cancelTask = id => cancelTask(st, id);
    if (shared.topAPI) input.topRealm = shared.topAPI;
    if (vmNatives.loadImage) {
      input.loadImage = (address, callback) => {
        const id = ++shared.nextTask;
        shared.tasks.set(id, { fn: loaded => { try { callback(loaded); } catch (error) {} }, st });
        vmNatives.loadImage(String(address), id);
      };
    }
    if (vmNatives.loadFrame) {
      input.loadFrame = (address, callback) => {
        const id = ++shared.nextTask;
        shared.tasks.set(id, { fn: loaded => { try { callback(loaded); } catch (error) {} }, st });
        vmNatives.loadFrame(String(address), id);
      };
    }
    const api = install(g, input);
    st.api = api;
    // 按 Realm 类型注册 C++ 惰性全局钩子：
    // - frame 以 freshKeys 中的 'Function' 为界，之前为惰性名称表，从 'Function' 起为初始已定义键并按表序重排
    // - top 沿用 shape.top.global 顺序（排除数字键与 @@ 符号键），保持与官网页面一致的枚举顺序
    // 依据见 aistudio/waa/waa.md「4. Firefox 宿主与键顺序 / 惰性全局名称与内建键顺序」
    if (realmName === 'frame') {
      const freshKeys = shape.frame.freshKeys;
      const split = shape.frame.freshSplit || (shape.frame.freshSplit = freshKeys.indexOf('Function'));
      const eagerKeys = shape.frame.eagerKeys || (shape.frame.eagerKeys = freshKeys.slice(split));
      const names = shape.frame.lazyKeyNames || (shape.frame.lazyKeyNames = freshKeys.slice(0, split));
      orderKeys(g, eagerKeys);
      const lazy = api.lazyResolved;
      const lazyMap = api.lazyMap;
      const stdLazy = api.stdLazySet;
      st.lazy = lazy;
      st.lazyMap = lazyMap;
      st.stdLazy = stdLazy;
      const toDelete = api.lazyDelete.slice();
      if (natives.hasOwn && natives.hasOwn(g, 'globalThis') && !lazy.has('globalThis')) {
        lazy.set('globalThis', getOwnPropertyDescriptor(g, 'globalThis'));
        toDelete.push('globalThis');
      }
      if (!stdLazy) {
        for (let i = 0; i < names.length; i++) {
          const name = names[i];
          if (name !== 'undefined' && !lazy.has(name) && !lazyMap.has(name)) {
            const descriptor = getOwnPropertyDescriptor(g, name);
            if (descriptor !== undefined) {
              lazy.set(name, descriptor);
              toDelete.push(name);
            }
          }
        }
      } else if (natives.hasOwn) {
        // installDOM 提前捕获的 E 构造器已物化在 iframe 全局对象上，保存描述符后删回惰性态以保持 Firefox 159 解析顺序
        for (let i = 0; i < names.length; i++) {
          const name = names[i];
          if (name !== 'undefined' && !lazy.has(name) && natives.hasOwn(g, name)) {
            const descriptor = getOwnPropertyDescriptor(g, name);
            if (descriptor !== undefined) {
              lazy.set(name, descriptor);
              toDelete.push(name);
            }
          }
        }
      }
      natives.lazyGlobals(name => resolveFrame(st, natives, name), enumOnly => enumerateFrame(st, natives, names, enumOnly), toDelete, names, g);
    } else if (realmName === 'top') {
      st.lazyMap = api.lazyMap;
      st.stdLazy = api.stdLazySet;
      st.resolved = api.resolvedTop;
      const baseTopOrder = shape.topOrder || (shape.topOrder = shape.top.global.filter(entry => !/^\d+$/.test(entry.n) && !entry.n.startsWith('@@')).map(entry => entry.n));
      natives.lazyGlobals(name => resolveTop(st, natives, name), enumOnly => enumerateTop(st, baseTopOrder, enumOnly), [], api.topLazyKeys, g);
      shared.topAPI = api;
    }
    shared.notifiers.set(g, api.reportRejection);
    shared.reporters.set(g, api.reportException);
    // iframe Realm 返回 null，Go 侧不保留持久句柄，使其从 DOM 移除后可立即被 GC 回收
    if (realmName !== 'top') {
      return null;
    }
    return {
      api,
      dispatch: (id, argument) => dispatchTask(shared, id, argument),
      report: error => {
        const target = shared.lastDispatchSt;
        shared.lastDispatchSt = null;
        if (target && target.api) target.api.reportException(error);
        else api.reportException(error);
      },
      activate: api.activate,
      mouseInput: api.mouseInput,
      keyInput: api.keyInput,
      warm: api.warm,
      shared,
      track: (promise, handled, global) => trackRejection(shared.rejections, promise, handled, global),
      notify: () => notifyRejections(shared, natives),
      reportMicrotask: (global, error) => {
        const report = shared.reporters.get(global);
        if (report) report(error);
      },
    };
  };
})()
