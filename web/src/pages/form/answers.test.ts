import { describe, expect, it } from 'vitest'
import type { Question, Questionnaire } from '@/state'
import { answerError, groupSkipped, matchesOption, prepareSubmission, updateChoices } from './answers'

const q = (id: string, overrides: Partial<Question> = {}): Question => ({ id, text: id, type: 'singleChoice', required: false, followup: [], number: 0, ...overrides })
const form = (questions: Question[], overrides: Partial<Questionnaire> = {}): Questionnaire => ({ id: 'baseline', name: 'Baseline', description: '', occurrence: 'once', dependency: [], questions, ...overrides })

describe('final active submission', () => {
  const baseline = form([
    q('trial'), q('size', { dependency: 'trial', dependencyValue: 'Ja' }),
    q('length', { dependency: 'trial', dependencyValue: 'Ja' }), q('violence'),
    q('choice', { type: 'multipleChoice', options: { value: ['A', 'B'], followup: ['Often', 'Never'] } }),
  ], { followup: [form([q('symptom'), q('details', { dependency: 'symptom', dependencyValue: 'Other' })], { id: 'pcl', dependency: ['violence'], dependencyValue: 'Ja' })] })
  it('removes hidden trial, PCL and deselected option follow-ups, without mutating the editing draft', () => {
    const draft = { trial: 'Nej', size: 'Mindre', length: '2cm', violence: 'Nej', followup_pcl_symptom: 'Other', followup_pcl_details: 'Sensitive', choice: ['B'], choice_0: 'Often', choice_1: 'Never' }
    const result = prepareSubmission(baseline, draft)
    expect(result.answers).toEqual({ trial: 'Nej', violence: 'Nej', choice: ['B'], choice_1: 'Never' })
    expect(result.errors).toEqual([])
    expect(draft.followup_pcl_details).toBe('Sensitive')
  })
  it('preserves valid active composite keys and checks required follow-up answers', () => {
    const active = form([q('gate', { followup: ['detail'], dependencyValue: 'Ja' }), q('detail', { type: 'text', required: true })])
    expect(prepareSubmission(active, { gate: 'Ja', gate_detail: 'Kept' }).answers).toEqual({ gate: 'Ja', gate_detail: 'Kept' })
    expect(prepareSubmission(active, { gate: 'Ja' }).errors[0].id).toBe('gate_detail')
    expect(prepareSubmission(active, { gate: 'Nej', gate_detail: 'Removed' }).answers).toEqual({ gate: 'Nej' })
  })
  it('re-evaluates downstream conditions after removing an inactive parent answer', () => {
    const chain = form([q('gate'), q('parent', { dependency: 'gate', dependencyValue: 'Ja' }), q('child', { dependency: 'parent', dependencyValue: 'Ja' })])
    expect(prepareSubmission(chain, { gate: 'Nej', parent: 'Ja', child: 'stale' }).answers).toEqual({ gate: 'Nej' })
  })
  it('accepts saved smoking answers after the med/men wording correction', () => {
    const option = 'Jag har rökt tidigare, men slutat vid {AMOUNT} års ålder'
    const saved = 'Jag har rökt tidigare, med slutat vid {25} års ålder'
    const question = q('smoking', { options: { value: [option] } })
    expect(matchesOption(saved, option)).toBe(true)
    expect(answerError(question, saved)).toBeUndefined()
    expect(prepareSubmission(form([question]), { smoking: saved }).answers.smoking).toBe(saved)
    expect(answerError(question, saved.replace('{25}', '{AMOUNT}'))).toBeTruthy()
  })
  it('validates optional provided values and required empty values consistently', () => {
    expect(answerError(q('age', { type: 'number', placeholder: 'år' }), '')).toBeUndefined()
    for (const value of ['-12', '1.5', 'NaN', 'Infinity', {}]) expect(answerError(q('age', { type: 'number', placeholder: 'år' }), value)).toBeTruthy()
    expect(answerError(q('weight', { type: 'number', placeholder: 'kg' }), '0')).toBeTruthy()
    expect(answerError(q('weight', { type: 'number', placeholder: 'kg' }), '72.5')).toBeUndefined()
    expect(answerError(q('pain', { type: 'painScale', required: true }), '0')).toBeUndefined()
    expect(answerError(q('comment', { type: 'text', required: true }), '')).toBeTruthy()
  })
})

describe('optional questionnaire answers', () => {
  it('keeps both childbirth counts together and makes Nej exclusive in either direction', () => {
    const birth = q('birth', { type: 'multipleChoice', options: {
      value: ['Nej', 'Ja, {AMOUNT} vaginalt', 'Ja, {AMOUNT} med kejsarsnitt'],
    } })
    const vaginal = 'Ja, {2} vaginalt'
    const caesarean = 'Ja, {1} med kejsarsnitt'
    const first = updateChoices(birth, ['Nej'], vaginal, true)
    const both = updateChoices(birth, first, caesarean, true)
    expect(both).toEqual([vaginal, caesarean])
    expect(answerError(birth, both)).toBeUndefined()
    expect(updateChoices(birth, both, 'Nej', true)).toEqual(['Nej'])
    expect(updateChoices(birth, ['Nej'], 'Nej', false)).toEqual([])
    expect(answerError(birth, ['Nej', vaginal])).toBeTruthy()
  })

  it('lists only active unanswered optional questions in display order', () => {
    const survey = form([
      q('intro', { type: 'section' }), q('gate'),
      q('hidden', { dependency: 'gate', dependencyValue: 'Ja' }),
      q('notes', { type: 'text' }), q('score', { type: 'painScale' }),
      q('choices', { type: 'multipleChoice' }), q('required', { required: true }),
    ])
    const result = prepareSubmission(survey, { gate: 'Nej', notes: ' ', score: 0, choices: [] })
    expect(result.skipped.map(item => item.id)).toEqual(['notes', 'choices'])
    expect(result.errors.map(item => item.id)).toEqual(['required'])
  })
})

it('separates optional comments from direct free-text questions', () => {
  const direct = q('when', { type: 'text', text: 'Hur länge sedan hände detta?' })
  const comments = ['Fri kommentar', '<p>Egna kommentarer om sexuella besvär</p>',
    'Här kan du skriva en fri kommentar om dina upplevelser'].map(text => q(text, { type: 'text', text }))
  expect(groupSkipped([comments[0], direct, ...comments.slice(1)])).toEqual({ questions: [direct], comments })
  expect(groupSkipped(comments)).toEqual({ questions: [], comments })
})
