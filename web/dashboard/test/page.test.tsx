import { beforeEach, expect, test } from 'vitest';
import { definePage, type PageProps } from '../src/shared/page';
import { inFrame, later, tick } from './tools';

// A page that shows its data, and whether these are for another address.
let props: PageProps<string>;
let answers: ReturnType<typeof later>[];
const page = definePage<string>({
  id: 'small',
  title: 'Small',
  Page: (given) => { props = given; return <p>{`${given.loaded?.data ?? 'nothing'}${given.stale ? ' (stale)' : ''}`}</p>; },
  keyOf: ({ state }) => state.repo,
  load: () => { const answer = later(); answers.push(answer); return answer.promise as Promise<string>; },
});
const t = inFrame(page as any);
const shown = () => t.$('p').textContent;
const open = (repo: string) => { void page.refresh(t.at({ repo })); };
beforeEach(() => { answers = []; });

test('newer data take the place of an answer on its way, and a part does not', async () => {
  open('a');
  answers[0].done('one');
  await tick();
  open('a');
  props.replace(props.loaded!, 'two');
  answers[1].done('late');
  await tick();
  expect(shown()).toBe('two');
  open('a');
  props.replace(props.loaded!, 'three', true);
  expect(shown()).toBe('three');
  answers[2].done('four');
  await tick();
  expect(shown()).toBe('four');
});

test('while another address is on its way, only a part is taken, and it stays data of the address before', async () => {
  open('a');
  answers[0].done('one');
  await tick();
  open('b');
  const before = props.loaded!;
  props.replace(before, 'two');
  expect(shown()).toBe('one (stale)');
  props.replace(before, 'three', true);
  expect(shown()).toBe('three (stale)');
  answers[1].done('of b');
  await tick();
  props.replace(before, 'too late', true); // the data before are not shown any more
  expect(shown()).toBe('of b');
});
