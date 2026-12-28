// Reviews of pull requests that this server makes on its own (Repos subview).
import { useLayoutEffect, useRef, useState } from 'react';
import { ADMIN_DISABLED_TIP, formatApiErr } from '../../rules/repos-rules';
import {
  type AutoReviewsResponse,
  filterReviews,
  REVIEW_STATUSES,
  type ReviewItem,
} from '../../rules/review-rules';
import { useActs } from '../../shared/act';
import { useFrame } from '../../shared/page';
import { EmptyState, Link, TextFilter } from '../../shared/parts';
import { Body, type Part } from '../../shared/tabs';
import { ReviewRollups, ReviewSetup, ReviewsTable } from '../reviews/components';
import { Feedback, type Said, SlideForm } from './forms';

export type Reviews = AutoReviewsResponse;
export interface ReviewFilter { repo: string; status: string }

function Results({ data, active }: { data: Reviews; active: boolean }) {
  const { state, ui } = useFrame();
  const all = data.items || [];
  const reviews: ReviewItem[] = filterReviews(all, state.search);
  useLayoutEffect(() => { if (active) ui.setSearchSummary(reviews.length, all.length, 'reviews'); });
  return (
    <>
      {reviews.length === 0 && all.length === 0 && (
        <EmptyState title="No auto-review runs recorded yet">
          Trigger a manual review or enable [auto_review] in repos.toml to review allowlisted PRs automatically.
        </EmptyState>
      )}
      {reviews.length === 0 && all.length > 0 && (
        <EmptyState title="No review runs match your filter">
          Adjust the search or status filter to view other runs.
        </EmptyState>
      )}
      {reviews.length > 0 && <ReviewsTable reviews={reviews} />}
    </>
  );
}

// The filters and the form stay when the reviews cannot be read, so that another filter can be tried.
export function ReviewPanel({
  part,
  active,
  admin,
  slugOf,
  filter,
  onFilter,
}: {
  part?: Part<Reviews>;
  active: boolean;
  admin: boolean;
  slugOf: (name: string) => string;
  filter: ReviewFilter;
  onFilter: (patch: Partial<ReviewFilter>) => void;
}) {
  const { state, ui } = useFrame();
  const { act, again, busy } = useActs();
  const sending = busy.has('review');
  const [open, setOpen] = useState(false);
  const [said, setSaid] = useState<Said | null>(null);
  const target = useRef<HTMLInputElement>(null);
  const number = useRef<HTMLInputElement>(null);
  const [first] = useState(() => ({ name: state.repo, slug: slugOf(state.repo) }));
  const offered = useRef(first); // the project that was put into the field last; anything else was typed
  const newest = useRef({ name: state.repo, slugOf });
  // What somebody has typed stays. Otherwise the field has the project of the page, or with a number the one
  // where that was typed. Its GitHub name can still come then, but a name that is known does not change any more.
  const follow = () => {
    const { name: was, slug: before } = offered.current;
    const draft = number.current!.value !== '';
    if (target.current!.value !== before || (draft && before !== was)) return;
    const name = draft ? was : newest.current.name;
    offered.current = { name, slug: newest.current.slugOf(name) };
    target.current!.value = offered.current.slug;
  };
  useLayoutEffect(() => {
    newest.current = { name: state.repo, slugOf };
    if (!sending) follow(); // the form is compared with what was sent
  });
  const run = (text: (field: string) => string, form: HTMLFormElement, unchanged: () => boolean) => {
    const [repo, mode, pr] = [text('triggerReviewRepo'), text('triggerReviewMode'), Number(text('triggerReviewPR'))];
    if (!repo || !Number.isInteger(pr) || pr <= 0) {
      return setSaid({ tone: 'danger', text: 'Enter a valid owner/repo and positive PR number.' });
    }
    void act({
      about: 'review',
      path: '/api/auto-reviews/run',
      body: { repo, pr, ...(mode && { mode }) },
      failed: formatApiErr,
      after: (answer) => {
        const status = (answer?.status || 'queued').toLowerCase();
        const what = `${answer?.repo || repo}#${answer?.pr || pr} (${answer?.mode || mode || 'default'})`;
        const done = status === 'already_queued' ? `Review already queued for ${what}.` : `Review queued (${status}) for ${what}.`;
        setSaid({ tone: 'ok', text: done });
        ui.emitToast(done, 'ok');
        if (unchanged()) {
          form.reset();
          target.current!.value = offered.current.slug;
          follow();
        } // unless the next one is being typed
      },
      onError: (reason) => setSaid({ tone: 'danger', text: reason }),
    });
  };
  return (
    <section className="panel-card" id="autoReviewsPanel">
      <div className="panel-head">
        <div className="repos-head-left">
          <h2 className="panel-title">Auto Reviews</h2>
          <Link className="btn btn-ghost btn-sm" view="reviews" to={{ repo: filter.repo || state.repo || '', params: filter.status ? { status: filter.status } : {} }}>
            Full history
          </Link>
        </div>
        <div className="form-row repos-review-filters">
          <TextFilter id="autoReviewRepoFilter" className="repos-review-repo-input" aria-label="Filter reviews by repository" placeholder="owner/repo" value={filter.repo || state.repo || ''} onDone={(repo) => onFilter({ repo })} />
          <select id="autoReviewStatusFilter" aria-label="Filter reviews by status" value={filter.status} onChange={(ev) => onFilter({ status: ev.target.value })}>
            <option value="">All statuses</option>
            {REVIEW_STATUSES.map((status) => <option key={status} value={status}>{status}</option>)}
          </select>
          <button type="button" className="btn btn-ghost btn-sm" data-action="refresh-reviews" onClick={() => void again()}>Refresh</button>
          <button type="button" className="btn btn-primary btn-sm" data-action="toggle-trigger-review" disabled={!admin} title={admin ? 'Trigger a manual PR auto-review' : ADMIN_DISABLED_TIP} onClick={() => setOpen(!open)}>Trigger Manual Review</button>
        </div>
      </div>
      {part?.data && <ReviewSetup data={part.data} />}
      <ReviewRollups rollups={part?.data?.rollups?.by_runner_model || []} />
      <SlideForm id="triggerReviewForm" about="review" open={open} admin={admin} submit="Run Review" close="Close" onClose={() => setOpen(false)} onSend={run} below={<Feedback id="triggerReviewMsg" said={said} />}>
        <span className="badge badge-info">Manual Review</span>
        <input ref={target} id="triggerReviewRepo" type="text" placeholder="owner/repo" defaultValue={first.slug} required />
        <input ref={number} id="triggerReviewPR" type="number" onInput={follow} min="1" placeholder="PR #" required />
        <select id="triggerReviewMode">
          <option value="">Default mode</option>
          {['shadow', 'comment', 'dry_run'].map((mode) => <option key={mode} value={mode}>{mode}</option>)}
        </select>
      </SlideForm>
      <Body part={part} active={active} retry={() => void again()}>{(data) => <Results data={data} active={active} />}</Body>
    </section>
  );
}
