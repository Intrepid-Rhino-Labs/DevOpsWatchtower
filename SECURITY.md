# Security

Please report vulnerabilities privately through GitHub: on this repository, **Security → Report a
vulnerability**. Do not open a public issue. You will hear back within a week, and a fix ships as a patch
release with a note in its release notes once collectors can be upgraded.

What helps: the version (`watchtower --version`), what an attacker needs (a network position, a token of
some kind, a signed-in account in some organization), and what they get.

Within scope: the collector, the agent, the dashboard, the install script and the release tarballs. Things
that are by design: anyone can read a published status page and the agent release a collector offers; the
home organization's rules file is trusted (its checks may reach private addresses and read environment
variables).
