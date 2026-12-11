import { useI18n } from '@/i18n'

const { t } = useI18n()

// SchemaType 是可视化编辑器中属性的类型，enum 按原类型写出 enum 取值，array 只出现在多维数组的元素上，空串表示原 Schema 未声明类型
export type SchemaType =
  | 'string'
  | 'number'
  | 'integer'
  | 'boolean'
  | 'object'
  | 'enum'
  | 'array'
  | ''

export const schemaTypes: SchemaType[] = [
  'string',
  'number',
  'integer',
  'boolean',
  'object',
  'enum',
]

// SchemaEntry 是可视化编辑器中的一个属性：
// - extra / itemExtra 保留属性与数组元素上编辑器未展示的 schema 字段（嵌套数组含其 items）
// - enumType 为枚举的原类型（空串为未声明），enumValues 保存读入时各枚举项的原始取值
export interface SchemaEntry {
  key: string
  type: SchemaType
  isArray?: boolean
  isRequired: boolean
  children?: SchemaEntry[]
  values?: string[]
  enumType?: string | string[]
  enumValues?: unknown[]
  extra?: Record<string, unknown>
  itemExtra?: Record<string, unknown>
}

export interface SchemaTree {
  children: SchemaEntry[]
  extra?: Record<string, unknown>
}

interface JSONSchema {
  type?: string | string[]
  enum?: unknown[]
  items?: JSONSchema
  properties?: Record<string, JSONSchema>
  propertyOrdering?: string[]
  required?: string[]
  [key: string]: unknown
}

// structuralKeys 是由编辑器结构生成的字段，其余字段原样保留
const structuralKeys = new Set([
  'type',
  'enum',
  'items',
  'properties',
  'propertyOrdering',
  'required',
])

// arrayKeys 是由编辑器的数组开关生成的字段，数组自身的其余字段原样保留
const arrayKeys = new Set(['type', 'items'])

function extras(schema: JSONSchema, keys = structuralKeys): Record<string, unknown> | undefined {
  const result = Object.fromEntries(Object.entries(schema).filter(([key]) => !keys.has(key)))
  return Object.keys(result).length > 0 ? result : undefined
}

function entries(schema: JSONSchema): SchemaEntry[] {
  const properties = schema.properties ?? {}
  const keys = schema.propertyOrdering?.length ? schema.propertyOrdering : Object.keys(properties)
  const required = new Set(schema.required ?? [])
  return keys.map((key) => entry(key, properties[key] ?? {}, required.has(key)))
}

function entry(key: string, schema: JSONSchema, isRequired: boolean): SchemaEntry {
  const isArray = schema.items !== undefined
  const extra = extras(schema, isArray ? arrayKeys : structuralKeys)
  const base = { key, isRequired, ...(extra ? { extra } : {}) }
  const source = schema.items ?? schema
  const itemExtra = isArray
    ? { ...extras(source), ...(source.items === undefined ? {} : { items: source.items }) }
    : undefined
  const array = {
    ...(isArray ? { isArray } : {}),
    ...(itemExtra && Object.keys(itemExtra).length > 0 ? { itemExtra } : {}),
  }
  if (source.enum?.length)
    return {
      ...base,
      type: 'enum',
      values: source.enum.map(String),
      ...(source.type !== 'string' ? { enumType: source.type ?? '' } : {}),
      enumValues: source.enum,
      ...array,
    }
  return {
    ...base,
    type: (source.type ?? '') as SchemaType,
    ...array,
    ...(source.properties ? { children: entries(source) } : {}),
  }
}

function parseJSON(text: string): unknown {
  try {
    return JSON.parse(text)
  } catch (error) {
    throw new Error(t('pg.invalidJson').replace('{detail}', (error as Error).message), {
      cause: error,
    })
  }
}

export function parseSchema(text: string): SchemaTree {
  if (text.trim() === '') return { children: [] }
  const value = parseJSON(text)
  if (typeof value !== 'object' || value === null || Array.isArray(value))
    throw new Error(t('pg.schemaNotObject'))
  const schema = value as JSONSchema
  if (schema.type && schema.type !== 'object') throw new Error(t('pg.schemaTypeObject'))
  const extra = extras(schema)
  return { children: schema.properties ? entries(schema) : [], ...(extra ? { extra } : {}) }
}

// enumValue 把编辑过的枚举文本按枚举类型转换，类型数组按其中非 null 的类型
function enumValue(type: string | string[] | undefined, value: string): unknown {
  const base = Array.isArray(type) ? type.find((item) => item !== 'null') : type
  if (base === 'number' || base === 'integer') return Number(value)
  if (base === 'boolean') return value === 'true'
  return value
}

function node(item: SchemaEntry): JSONSchema {
  if (item.type === 'enum') {
    const values = (item.values ?? []).map((value, index) =>
      item.enumValues && index < item.enumValues.length && String(item.enumValues[index]) === value
        ? item.enumValues[index]
        : enumValue(item.enumType, value),
    )
    return item.enumType === ''
      ? { enum: values }
      : { type: item.enumType ?? 'string', enum: values }
  }
  const result: JSONSchema = item.type ? { type: item.type } : {}
  if (item.children) Object.assign(result, objectBody(item.children))
  return result
}

function objectBody(children: SchemaEntry[]): JSONSchema {
  const required = children.filter((item) => item.isRequired).map((item) => item.key)
  return {
    properties: Object.fromEntries(
      children.map((item) => {
        const schema = item.isArray
          ? { type: 'array', items: { ...node(item), ...item.itemExtra } }
          : node(item)
        return [item.key, { ...schema, ...item.extra }]
      }),
    ),
    propertyOrdering: children.map((item) => item.key),
    ...(required.length > 0 ? { required } : {}),
  }
}

export function schemaText(tree: SchemaTree): string {
  if (tree.children.length === 0 && !tree.extra) return ''
  const schema =
    tree.children.length === 0
      ? { ...tree.extra }
      : { type: 'object', ...objectBody(tree.children), ...tree.extra }
  return JSON.stringify(schema, null, 2)
}

export function schemaIssue(children: SchemaEntry[]): string {
  const keys = new Set<string>()
  for (const item of children) {
    if (item.key.trim() === '') return t('pg.propertyNameRequired')
    if (keys.has(item.key)) return t('pg.propertyDuplicate').replace('{name}', item.key)
    keys.add(item.key)
    const nested = schemaIssue(item.children ?? [])
    if (nested !== '') return nested
  }
  return ''
}

export function newEntry(): SchemaEntry {
  return { key: '', type: 'string', isRequired: true }
}

// FunctionDeclaration 是函数声明可视化编辑器中的一项，parameters 为 schema JSON 文本，未添加参数时为 undefined
export interface FunctionDeclaration {
  name: string
  description: string
  parameters?: string
  extra?: Record<string, unknown>
}

const functionBehaviors = new Set(['BLOCKING', 'NON_BLOCKING'])

export function parseFunctions(text: string): FunctionDeclaration[] {
  if (text.trim() === '') return []
  const value = parseJSON(text)
  if (!Array.isArray(value)) throw new Error(t('pg.functionsNotArray'))
  return value.map((item: unknown) => {
    if (typeof item !== 'object' || item === null || Array.isArray(item))
      throw new Error(t('pg.functionNotObject'))
    const { name, description, parameters, ...extra } = item as Record<string, unknown>
    if (typeof name !== 'string') throw new Error(t('pg.functionNameString'))
    if (typeof description !== 'string') throw new Error(t('pg.functionDescriptionString'))
    if (
      extra.behavior !== undefined &&
      !(typeof extra.behavior === 'string' && functionBehaviors.has(extra.behavior.toUpperCase()))
    )
      throw new Error(
        t('pg.functionBehaviorInvalid').replace('{value}', JSON.stringify(extra.behavior)),
      )
    return {
      name,
      description,
      ...(parameters === undefined ? {} : { parameters: JSON.stringify(parameters, null, 2) }),
      ...(Object.keys(extra).length > 0 ? { extra } : {}),
    }
  })
}

// withPropertyOrdering 为缺少 propertyOrdering 的对象 schema 按属性顺序补上，嵌套属性与数组元素同样处理
function withPropertyOrdering(schema: JSONSchema): JSONSchema {
  const result: JSONSchema = { ...schema }
  if (schema.items) result.items = withPropertyOrdering(schema.items)
  if (schema.properties) {
    result.properties = Object.fromEntries(
      Object.entries(schema.properties).map(([key, value]) => [key, withPropertyOrdering(value)]),
    )
    if (!schema.propertyOrdering && Object.keys(schema.properties).length > 0)
      result.propertyOrdering = Object.keys(schema.properties)
  }
  return result
}

// orderedFunctionsText 为函数声明参数中的对象 schema 补上 propertyOrdering 后写回 JSON 数组，与官网保存后发送的声明一致
export function orderedFunctionsText(text: string): string {
  if (text.trim() === '') return ''
  const declarations = JSON.parse(text) as Record<string, unknown>[]
  return JSON.stringify(
    declarations.map((item) =>
      item.parameters
        ? { ...item, parameters: withPropertyOrdering(item.parameters as JSONSchema) }
        : item,
    ),
    null,
    2,
  )
}

export function functionsText(declarations: FunctionDeclaration[]): string {
  if (declarations.length === 0) return ''
  return JSON.stringify(
    declarations.map((item) => {
      if (item.name === '') throw new Error(t('pg.functionNameRequired'))
      if (item.description === '') throw new Error(t('pg.functionDescriptionRequired'))
      return {
        name: item.name,
        description: item.description,
        ...(item.parameters ? { parameters: JSON.parse(item.parameters) as unknown } : {}),
        ...item.extra,
      }
    }),
    null,
    2,
  )
}
