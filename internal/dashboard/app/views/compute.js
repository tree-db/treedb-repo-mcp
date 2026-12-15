export default {
  id: 'compute',
  title: 'Compute & Leases',
  searchPlaceholder: 'Filter hosts, active leases, waitlist, or cooperative locks…',
  mount(ctx) {
    const { el, clearAndAppend } = ctx.ui;
    clearAndAppend(ctx.root, [
      el('section', { class: 'panel view-stub', 'data-view': 'compute' },
        el('div', { class: 'panel-head' },
          el('h2', { class: 'panel-title' }, 'Compute & Leases'),
          el('span', { class: 'badge' }, 'Preview'),
        ),
        el('p', { class: 'muted' }, 'Compute Pool, FIFO Waitlist, and Cooperative Leases view module (implemented in D5 #470).'),
      ),
    ]);
  },
  async refresh() {},
  unmount() {},
};
