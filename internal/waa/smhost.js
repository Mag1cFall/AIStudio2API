// smhost.js 为一个 Realm 组装宿主安装脚本的 input：计时器、任务、模板对象、品牌检查、Promise 拒绝通知与 Go 原生函数
(function buildHost(natives, installDOM, install, config, shared) {
  'use strict';
  const g = globalThis;
  const { Object, Array, Number, String, Boolean, Map, Set, WeakMap, Symbol, Math, JSON, Reflect, ArrayBuffer } = g;
  const defineProperty = Object.defineProperty;
  const getOwnPropertyDescriptor = Object.getOwnPropertyDescriptor;
  const getOwnPropertyNames = Object.getOwnPropertyNames;
  const apply = Reflect.apply;
  const parseJSON = JSON.parse;
  const mathFloor = Math.floor;
  const mathTrunc = Math.trunc;
  const arrayBufferTransfer = ArrayBuffer.prototype.transfer;
  const arrayBufferDetached = getOwnPropertyDescriptor(ArrayBuffer.prototype, 'detached').get;
  const indirectEval = g.eval;
  const now = natives.now;
  const taskStarted = natives.taskStarted;
  if (!shared) {
    shared = {
      registry: { native: new WeakMap(), trusted: new WeakMap() },
      shape: parseJSON(config.shapeJSON),
      brands: new WeakMap(),
      storage: {},
      blobURLs: new Map(),
      topAPI: null,
      notifiers: new Map(),
      reporters: new Map(),
      rejections: { pending: [], handled: [], notified: new Map() },
    };
    // 各接口默认值在首次读取时由宿主的只读形状表解析
    const defaults = shared.shape.defaults;
    for (const name of parseJSON(config.shapeDefaults)) {
      defineProperty(defaults, name, {
        configurable: true,
        enumerable: true,
        get() {
          const value = parseJSON(natives.shapeEntry('defaults', name));
          defineProperty(defaults, name, { configurable: true, enumerable: true, writable: true, value });
          return value;
        },
      });
    }
    // members 返回接口 name 的原型成员，首次读取时由宿主的只读形状表解析
    const members = new Map();
    shared.shape.members = name => {
      let value = members.get(name);
      if (!value) members.set(name, value = parseJSON(natives.shapeEntry('pr', name)));
      return value;
    };
    // iface 返回接口 name 的元信息（不含原型成员），首次读取时由宿主的只读形状表解析
    const ifaces = new Map();
    shared.shape.iface = name => {
      let value = ifaces.get(name);
      if (!value) {
        const raw = natives.shapeEntry('iface', name);
        if (!raw) return undefined;
        ifaces.set(name, value = parseJSON(raw));
      }
      return value;
    };
  }
  const registry = shared.registry;
  const brands = shared.brands;
  const realmName = config.realm;
  const started = config.started;
  let lazy = null;
  let lazySpecs = null;
  const parents = shared.shape.interfaces.parents;
  const aliases = { Image: 'HTMLImageElement', Audio: 'HTMLAudioElement', Option: 'HTMLOptionElement' };
  const factories = { HTMLImageElement: 'Image', HTMLAudioElement: 'Audio', HTMLOptionElement: 'Option' };
  const numberNames = ['isNaN', 'isFinite', 'parseInt', 'parseFloat', 'NaN', 'Infinity', 'Number'];
  const stringNames = ['escape', 'unescape', 'decodeURI', 'encodeURI', 'decodeURIComponent', 'encodeURIComponent', 'String'];
  const errorDependents = new Set(['InternalError', 'AggregateError', 'EvalError', 'RangeError', 'ReferenceError', 'SuppressedError', 'SyntaxError', 'TypeError', 'URIError', 'WebAssembly']);
  const hasLazy = name => Boolean((lazy && lazy.has(name)) || (lazySpecs && lazySpecs.has(name)));
  // resolve 在首次使用时恢复名称及同组标准属性与工厂函数（Firefox 159 访问 WebIDL 子接口不再定义父接口构造器）
  const resolve = name => {
    if (!hasLazy(name)) return false;
    const define = key => {
      if (lazy && lazy.has(key)) {
        const descriptor = lazy.get(key);
        lazy.delete(key);
        if (descriptor !== undefined) defineProperty(g, key, descriptor);
        return;
      }
      if (lazySpecs && lazySpecs.has(key)) {
        const spec = lazySpecs.get(key);
        lazySpecs.delete(key);
        const descriptor = api.buildGlobal(spec);
        if (descriptor) defineProperty(g, key, descriptor);
      }
    };
    if (aliases[name]) name = aliases[name];
    if (numberNames.includes(name)) {
      for (const key of numberNames) define(key);
    } else if (stringNames.includes(name)) {
      for (const key of stringNames) define(key);
    } else {
      if (errorDependents.has(name)) resolve('Error');
      define(name);
      if (factories[name]) define(factories[name]);
    }
    return true;
  };

  const tasks = new Map();
  let nextTask = 0;
  // schedule 在 delay 毫秒后由事件循环执行 fn，返回任务 ID
  const schedule = (delay, fn) => {
    const id = ++nextTask;
    tasks.set(id, fn);
    natives.schedule(delay, id);
    return id;
  };
  // cancelTask 取消尚未执行的宿主任务
  const cancelTask = id => {
    if (!tasks.delete(id)) return;
    natives.cancel(id);
  };
  // dispatch 执行事件循环到期的任务，异常交给 Go 报告
  const dispatch = (id, argument) => {
    const fn = tasks.get(id);
    if (fn === undefined) return;
    tasks.delete(id);
    fn(argument);
  };

  const active = new Map();
  let nextTimer = 0;
  let nesting = 0;
  // toInteger 按 ToIntegerOrInfinity 取整，NaN 为 0
  const toInteger = value => {
    const number = +value;
    return number !== number ? 0 : mathTrunc(number);
  };
  // startTimer 按 Firefox 的嵌套钳制规则启动 setTimeout 或 setInterval
  const startTimer = (handler, delayValue, args, repeat) => {
    const callable = typeof handler === 'function';
    let source = '';
    if (!callable) {
      const trusted = handler !== null && typeof handler === 'object' ? registry.trusted.get(handler) : undefined;
      if (trusted === undefined && config.trustedTypes) {
        throw new TypeError('Window.' + (repeat ? 'setInterval' : 'setTimeout') + ': Sink type mismatch violation blocked by CSP');
      }
      source = trusted === undefined ? String(handler) : trusted;
    }
    const id = ++nextTimer;
    let delay = toInteger(delayValue);
    if (delay < 0) delay = 0;
    if ((repeat || nesting >= 4) && delay < 4) delay = 4;
    const level = nesting + 1;
    const fire = () => {
      if (!active.has(id)) return;
      if (repeat) active.set(id, schedule(delay, fire));
      else active.delete(id);
      const previous = nesting;
      nesting = level;
      try {
        if (callable) apply(handler, g, args);
        else indirectEval(source);
      } finally {
        nesting = previous;
      }
    };
    active.set(id, schedule(delay, fire));
    return id;
  };

  const ancestors = Object.create(null);
  // isA 判断 iface 是否为 target 或继承自 target，按需缓存已访问接口的祖先集合
  const isA = (iface, target) => {
    if (iface === target) return true;
    let set = ancestors[iface];
    if (set === undefined) {
      set = new Set([iface]);
      for (let current = parents[iface]; current; current = parents[current]) set.add(current);
      ancestors[iface] = set;
    }
    return set.has(target);
  };
  let resolver = null;
  // materialize 在接口原型首次被访问或枚举时一次性定义其成员
  const materialize = (object, id) => {
    resolver(object, id);
  };
  // orderKeys 把自有字符串键从首个与 names 顺序不同的位置起按 names 顺序重新定义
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
  // record 解析 Go 返回的 URL 记录
  const record = text => text === null ? null : parseJSON(text);

  const input = {
    markNative(fn, source) {
      if (fn !== null && (typeof fn === 'object' || typeof fn === 'function')) registry.native.set(fn, String(source));
      return fn;
    },
    nativeSource(object) {
      return object !== null && (typeof object === 'object' || typeof object === 'function') ? registry.native.get(object) : undefined;
    },
    trust(object, text) {
      if (object !== null && (typeof object === 'object' || typeof object === 'function')) registry.trusted.set(object, String(text));
    },
    timers: {
      setTimeout: (callback, delay, ...args) => startTimer(callback, delay, args, false),
      setInterval: (callback, delay, ...args) => startTimer(callback, delay, args, true),
      clear: id => {
        const key = toInteger(id);
        const taskID = active.get(key);
        if (taskID !== undefined) {
          active.delete(key);
          cancelTask(taskID);
        }
      },
    },
    installDOM,
    shape: shared.shape,
    brands,
    isA: (iface, target) => isA(String(iface), String(target)),
    brandCheck(self, iface) {
      if (self === undefined || self === null) self = g;
      if (typeof self !== 'object' && typeof self !== 'function') return null;
      const brand = brands.get(self);
      if (brand && brand.iface !== undefined && isA(String(brand.iface), String(iface))) return brand;
      return null;
    },
    storage: shared.storage,
    blobURLs: shared.blobURLs,
    realm: realmName,
    profile: parseJSON(config.profileJSON),
    timeOrigin: config.timeOrigin,
    performanceNow: () => mathFloor(now() - started),
    inputNow: () => mathFloor(taskStarted() - started),
    preciseNow: () => mathFloor((now() - started) * 1000) / 1000,
    queueTask(delay, callback) {
      const wait = +delay;
      return schedule(wait > 0 ? wait : 0, () => { callback(); });
    },
    cancelTask,
    incumbent: natives.incumbent,
    kindOf: natives.kindOf,
    transferBuffer: (buffer, length) => apply(arrayBufferTransfer, buffer, [length]),
    bufferDetached: buffer => apply(arrayBufferDetached, buffer, []),
    throwLocation: natives.throwLocation,
    callListener: natives.callListener,
    digest: (name, data) => natives.digest(String(name), data),
    encodingName: label => natives.encodingName(String(label)),
    templatedObject(id, proto) {
      return natives.templateObject(proto, object => materialize(object, id));
    },
    setTemplateResolver(resolve) { resolver = resolve; },
    parseURL: (text, base) => record(natives.parseURL(String(text), base === undefined ? undefined : String(base))),
    updateURL: (href, field, value) => record(natives.updateURL(String(href), String(field), String(value))),
    randomUUID: () => natives.randomUUID(),
    randomBytes: size => natives.randomBytes(toInteger(size)),
    decodeText: (name, data, fatal) => natives.decodeText(String(name), data, Boolean(fatal)),
    decodeDataImage: address => parseJSON(natives.decodeDataImage(String(address))),
    decodeBlobImage: (data, mime) => parseJSON(natives.decodeBlobImage(data, String(mime))),
    orderKeys,
  };
  if (shared.topAPI) input.topRealm = shared.topAPI;
  if (natives.createIframeWindow) input.createIframeWindow = () => natives.createIframeWindow();
  if (natives.loadImage) {
    input.loadImage = (address, callback) => {
      const id = ++nextTask;
      tasks.set(id, loaded => { try { callback(loaded); } catch (error) {} });
      natives.loadImage(String(address), id);
    };
  }
  if (natives.loadFrame) {
    input.loadFrame = (address, callback) => {
      const id = ++nextTask;
      tasks.set(id, loaded => { try { callback(loaded); } catch (error) {} });
      natives.loadFrame(String(address), id);
    };
  }
  const api = install(input);
  if (realmName === 'frame') {
    const split = shared.shape.frame.freshKeys.indexOf('Function');
    orderKeys(g, shared.shape.frame.freshKeys.slice(split));
    const names = shared.shape.frame.freshKeys.slice(0, split);
    lazy = api.lazyResolved;
    lazySpecs = api.lazySpecs;
    const toDelete = api.lazyDelete.slice();
    for (const name of names) {
      if (name !== 'undefined' && !lazy.has(name) && !lazySpecs.has(name)) {
        const descriptor = getOwnPropertyDescriptor(g, name);
        if (descriptor !== undefined) {
          lazy.set(name, descriptor);
          toDelete.push(name);
        }
      }
    }
    const enumerate = enumerableOnly => {
      if (enumerableOnly) return names.filter(name => {
        if (lazy.has(name)) return lazy.get(name).enumerable;
        const spec = lazySpecs.get(name);
        return Boolean(spec && spec.f && spec.f.indexOf('e') >= 0);
      });
      const result = names.filter(name => name === 'undefined' || lazy.has(name) || lazySpecs.has(name));
      resolve('globalThis');
      return result;
    };
    natives.lazyGlobals(resolve, enumerate, toDelete, names);
  } else if (realmName === 'top') {
    const topLazy = api.lazySpecs;
    const topOrder = shared.shape.top.global.filter(entry => !/^\d+$/.test(entry.n) && !entry.n.startsWith('@@')).map(entry => entry.n);
    const hasOwn = Object.prototype.hasOwnProperty;
    const resolveTop = name => {
      const spec = topLazy.get(name);
      if (spec === undefined) return false;
      topLazy.delete(name);
      const descriptor = api.buildGlobal(spec);
      if (!descriptor) return false;
      defineProperty(g, name, descriptor);
      return true;
    };
    const enumerateTop = enumerableOnly => {
      const result = [];
      for (let index = 0; hasOwn.call(g, String(index)); index++) result.push(String(index));
      for (let index = 0; index < topOrder.length; index++) {
        const name = topOrder[index];
        const spec = topLazy.get(name);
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
    natives.lazyGlobals(resolveTop, enumerateTop, [], [...topLazy.keys()]);
    shared.topAPI = api;
  }
  shared.notifiers.set(g, api.reportRejection);
  shared.reporters.set(g, api.reportException);
  const queue = shared.rejections;
  return {
    api,
    dispatch,
    report: error => api.reportException(error),
    // activate 在顶层页面记录一次用户点击或按键
    activate: () => api.activate(),
    // mouseInput 在顶层页面按 Firefox 可信鼠标输入依次派发事件
    mouseInput: (nodes, rects, target, left, point, movement, blurred, focused, types) => api.mouseInput(nodes, rects, target, left, point, movement, blurred, focused, types),
    // keyInput 在顶层页面按 Firefox 可信键盘输入依次派发事件
    keyInput: (target, text, types) => api.keyInput(target, text, types),
    // warm 在启动后的宿主空闲中预先物化请求路径热接口，不推进时钟、不改页面状态
    warm: () => api.warm(),
    shared,
    // track 按 Promise 拒绝跟踪事件维护未处理与已处理队列
    track(promise, handled, global) {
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
    },
    // notify 为仍未处理的拒绝派发 unhandledrejection，为通知后才处理的拒绝派发 rejectionhandled
    notify() {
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
    },
    // reportMicrotask 把微任务回调的异常交给所属 Realm 报告
    reportMicrotask(global, error) {
      const report = shared.reporters.get(global);
      if (report) report(error);
    },
  };
})
