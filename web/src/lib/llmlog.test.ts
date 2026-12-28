// Тесты читаемого разбора тел LLM-вызовов: сообщения, вложенный input,
// инструменты и их результаты, ответ модели, устойчивость к мусору.
import { test, expect } from 'bun:test'
import {
  parseRequest, parseResponse, buildInputNodes, buildOutputNodes,
  buildToolNodes, toolSummary, type FieldNode,
} from './llmlog'

// Настоящая структура extract-задачи: {"input":{"source":...,"context":...}}.
const extractInput = {
  source: { id: 'm-1', author: 42, date: '1936-01-02', text: 'Гарнизон крепости укрепил рубеж.' },
  context: {
    entities: ['SU', 'SU-fort'],
    aliases: { SU: ['Советский Союз', 'СССР'], 'SU-fort': ['крепость'] },
    keys: { 'SU-fort': ['place'] },
    date: '1936-01-02',
    facts: [{ subject: 'SU-fort', key: 'control', value: 'SU' }],
  },
}

// Настоящий ответ extract: effects/unresolved.
const extractOut = {
  effects: [
    { subject: 'SU-fort', key: 'defense', op: 'set', value: 3, quote: 'укрепил рубеж', at: '1936-01-02' },
    { subject: 'SU-fort', key: 'control', op: 'set', value: 'SU', quote: 'Гарнизон', at: '1936-01-02' },
  ],
  unresolved: ['сообщение о погоде не даёт эффекта'],
}

function findLabel(nodes: FieldNode[], label: string): FieldNode | undefined {
  for (const n of nodes) {
    if (n.label.startsWith(label)) return n
    if (n.kind === 'group') {
      const found = findLabel(n.children, label)
      if (found) return found
    }
  }
  return undefined
}

test('parseRequest: инструкции, input, результаты tools и дополнительные messages', () => {
  const body = JSON.stringify({
    model: 'm1',
    messages: [
      { role: 'system', content: 'Инструкция раз.' },
      { role: 'system', content: 'Инструкция два.' },
      { role: 'user', content: JSON.stringify({ input: extractInput }) },
      { role: 'assistant', content: null, tool_calls: [{ id: 'c1', type: 'function', function: { name: 'read_state', arguments: '{"date":"1936-01-02"}' } }] },
      { role: 'tool', name: 'read_state', tool_call_id: 'c1', content: '{"facts":[{"subject":"SU-fort"}]}' },
      { role: 'user', content: 'финальное уточнение ведущего' },
    ],
    tools: [{ type: 'function', function: { name: 'read_state', description: 'читает состояние' } }],
  })
  const r = parseRequest(body)
  expect(r.parsed).toBe(true)
  expect(r.system).toContain('Инструкция раз.')
  expect(r.system).toContain('Инструкция два.')
  // user с input, tool-результат и дополнительное user-сообщение — ничего не потеряно.
  expect(r.messages.map((m) => m.role)).toEqual(['user', 'assistant', 'tool', 'user'])
  const task = r.messages[0]
  expect((task.input as Record<string, unknown>).source).toEqual(extractInput.source)
  const toolMsg = r.messages[2]
  expect(toolMsg.name).toBe('read_state')
  expect(toolMsg.resultJson).toEqual({ facts: [{ subject: 'SU-fort' }] })
  expect(r.messages[3].text).toBe('финальное уточнение ведущего')
  expect(r.tools[0].name).toBe('read_state')
})

test('buildInputNodes: source.text первым и выделенным, справочники сворачиваемые', () => {
  const nodes = buildInputNodes(extractInput)
  // Текст сообщения — первым узлом, выделенный.
  expect(nodes[0]).toMatchObject({ kind: 'text', strong: true, label: 'Источник — текст сообщения' })
  expect((nodes[0] as Extract<FieldNode, { kind: 'text' }>).text).toBe('Гарнизон крепости укрепил рубеж.')
  // Остальные поля source после текста, сам source в общем списке не дублируется.
  expect(nodes.some((n) => n.key === 'source' && n.label.startsWith('Источник ('))).toBe(false)
  // Тяжёлый справочник aliases — сворачиваемая группа.
  const aliases = findLabel(nodes, 'Справочник сущностей')
  expect(aliases?.kind).toBe('group')
  expect((aliases as Extract<FieldNode, { kind: 'group' }>).collapsible).toBe(true)
  // Внутри — читабельные значения, не JSON-стена.
  const kids = (aliases as Extract<FieldNode, { kind: 'group' }>).children
  expect(kids[0]).toMatchObject({ kind: 'list', key: 'SU' })
  const items = (kids[0] as Extract<FieldNode, { kind: 'list' }>).items
  expect(items[0]).toMatchObject({ kind: 'text', text: 'Советский Союз' })
  // Контекст с датой и фактами присутствует как группа.
  expect(findLabel(nodes, 'Контекст')?.kind).toBe('group')
})

test('buildOutputNodes: effects со коротким описанием, unresolved списком', () => {
  const nodes = buildOutputNodes(extractOut)
  const effects = findLabel(nodes, 'Извлечённые события')
  expect(effects?.kind).toBe('list')
  const items = (effects as Extract<FieldNode, { kind: 'list' }>).items
  expect(items).toHaveLength(2)
  // Короткое описание эффекта в заголовке элемента.
  expect(items[0].label).toBe('Извлечённые события 1: SU-fort: Оборона → 3')
  const first = items[0] as Extract<FieldNode, { kind: 'group' }>
  expect(first.children.map((c) => c.key)).toEqual(expect.arrayContaining(['subject', 'key', 'op', 'value', 'quote']))
  // unresolved — список строк, не JSON.
  const unres = findLabel(nodes, 'Неразобранные места')
  expect(unres?.kind).toBe('list')
  expect(((unres as Extract<FieldNode, { kind: 'list' }>).items[0] as Extract<FieldNode, { kind: 'text' }>).text)
    .toContain('не даёт эффекта')
})

test('buildOutputNodes: сложный ответ battle со сторонами и ущербом', () => {
  const battle = {
    outcome: 'partial',
    summary: 'Обе стороны достигли части целей.',
    sides: {
      A: { goals_met: ['прорыв'], goals_failed: ['окружение'], breakthroughs: [], damage: { personnel: { min: 10, max: 30, unit: 'чел.', basis: 'потери в боях', source: 'e-1' } } },
      B: { goals_met: [], goals_failed: ['удержание рубежа'], breakthroughs: [], damage: {} },
    },
    changes: [{ place: 'SU-fort', control: 'SU' }],
    caveats: ['потери стороны B неизвестны'],
  }
  const nodes = buildOutputNodes(battle)
  expect(findLabel(nodes, 'Исход')).toMatchObject({ kind: 'text', text: 'partial' })
  const sides = findLabel(nodes, 'Разбор сторон')
  expect(sides?.kind).toBe('group')
  const kids = (sides as Extract<FieldNode, { kind: 'group' }>).children
  // Сторона A — группа с читаемым разбором, а не JSON.
  const sideA = kids.find((k) => k.key === 'A')
  expect(sideA?.kind).toBe('group')
  const aKids = (sideA as Extract<FieldNode, { kind: 'group' }>).children
  const dmg = aKids.find((k) => k.key === 'damage')
  expect(dmg?.kind).toBe('group')
  const dmgKids = (dmg as Extract<FieldNode, { kind: 'group' }>).children
  const pers = dmgKids.find((k) => k.key === 'personnel')
  const persKids = (pers as Extract<FieldNode, { kind: 'group' }>).children
  expect(findLabel(persKids, 'Минимум')).toMatchObject({ kind: 'text', text: '10' })
  expect(findLabel(persKids, 'Единица')).toMatchObject({ kind: 'text', text: 'чел.' })
  // Стороны не теряются.
  expect(kids.some((k) => k.key === 'B')).toBe(true)
})

test('parseResponse: content JSON, tool_calls и usage', () => {
  const body = JSON.stringify({
    choices: [{ message: { role: 'assistant', content: JSON.stringify(extractOut) }, finish_reason: 'stop' }],
    usage: { prompt_tokens: 10, completion_tokens: 5, total_tokens: 15 },
  })
  const r = parseResponse(body)
  expect(r.parsed).toBe(true)
  expect(r.finishReason).toBe('stop')
  expect(r.contentJson).toEqual(extractOut)
  expect(r.usage).toEqual({ prompt: 10, completion: 5, total: 15 })
})

test('parseResponse: tool_calls с аргументами и пустые случаи', () => {
  const body = JSON.stringify({
    choices: [{
      message: {
        role: 'assistant', content: null,
        tool_calls: [
          { id: '1', type: 'function', function: { name: 'search_events', arguments: '{"query":"флот","limit":5}' } },
          { id: '2', type: 'function', function: { name: 'read_map', arguments: '{}' } },
        ],
      },
      finish_reason: 'tool_calls',
    }],
  })
  const r = parseResponse(body)
  expect(r.toolCalls).toHaveLength(2)
  expect(r.toolCalls[0].argsJson).toEqual({ query: 'флот', limit: 5 })
  // Аргументы вызова читабельными полями, не JSON-стеной.
  const nodes = buildToolNodes(r.toolCalls[0].argsJson)
  expect(findLabel(nodes, 'query')?.kind).toBe('text')
  expect(((findLabel(nodes, 'query')) as Extract<FieldNode, { kind: 'text' }>).text).toBe('флот')
  expect(toolSummary(r.toolCalls[1])).toBe('read_map ()')
  // Пустые/строковые ответы не падают.
  expect(parseResponse('').content).toBe('')
  expect(parseResponse('не json').content).toBe('не json')
  expect(parseResponse(JSON.stringify({ choices: [] })).usage).toBeNull()
  // Пустой объект ответа → пустое дерево, строка-ответ не теряется.
  expect(buildToolNodes(null)).toEqual([])
  expect(buildToolNodes([1, 'a'])).toHaveLength(1)
  expect(parseRequest('не json').parsed).toBe(false)
  expect(parseRequest('').messages).toEqual([])
})
