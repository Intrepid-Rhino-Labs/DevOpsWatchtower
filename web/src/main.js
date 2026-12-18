import { createApp } from 'vue'
import { createRouter, createWebHistory } from 'vue-router'
import './style.css'
import App from './App.vue'
import SignIn from './pages/SignIn.vue'
import SignUp from './pages/SignUp.vue'
import StatusPage from './pages/StatusPage.vue'
import StatusLink from './pages/StatusLink.vue'
import LinkSignIn from './pages/LinkSignIn.vue'
import Fleet from './pages/Fleet.vue'
import Host from './pages/Host.vue'
import Settings from './pages/Settings.vue'
import Live from './pages/Live.vue'
import Alarms from './pages/Alarms.vue'
import Deployments from './pages/Deployments.vue'

// With addresses (acme.watchtower.example.com), every address's /status is its own public page; the
// collector says so at /api/v1/host.
const site = await fetch('/api/v1/host').then((r) => (r.ok ? r.json() : {})).catch(() => ({}))

const ownPage = site.hosts
  ? [
      { path: '/status', component: StatusPage, props: { own: true }, meta: { public: true, open: true } },
      { path: '/status/confirm', component: StatusLink, props: { own: true }, meta: { public: true, open: true, action: 'confirm' } },
      { path: '/status/unsubscribe', component: StatusLink, props: { own: true }, meta: { public: true, open: true, action: 'unsubscribe' } },
    ]
  : []

const router = createRouter({
  history: createWebHistory(),
  routes: [
    ...ownPage,
    { path: '/', component: Fleet },
    { path: '/hosts/:source', component: Host, props: true },
    { path: '/hosts/:source/live', component: Live, props: true },
    { path: '/alarms', component: Alarms },
    { path: '/deployments', component: Deployments },
    { path: '/settings', redirect: '/settings/profile' },
    { path: '/settings/:section(profile|organization|people|enrollment|tokens|hooks|status|rules|audit)', component: Settings, props: true },
    { path: '/signin', component: SignIn, meta: { public: true } },
    { path: '/signup', component: SignUp, meta: { public: true } },
    { path: '/status/:slug', component: StatusPage, meta: { public: true, open: true } },
    { path: '/status/:slug/confirm', component: StatusLink, meta: { public: true, open: true, action: 'confirm' } },
    { path: '/status/:slug/unsubscribe', component: StatusLink, meta: { public: true, open: true, action: 'unsubscribe' } },
    { path: '/auth/link', component: LinkSignIn, meta: { public: true } },
  ],
  scrollBehavior: (to, from, saved) => saved ?? (to.path === from.path ? undefined : { top: 0 }),
})

createApp(App).use(router).mount('#app')
