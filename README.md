![Hero image](docs/images/hero-D.png#gh-dark-mode-only)
![Hero image](docs/images/hero-L.png#gh-light-mode-only)

Milo is a "system of action" for product-led, B2B companies. Think of
it like a control plane for modern service providers, built on top of a
comprehensive system of record that ties together key parts of your business.

## Why We're Building Milo

Over the last two decades scaling infrastructure clouds (Voxel, Packet,
SoftLayer, StackPath), we've spent a lot of time building or stitching together
the pieces required to run a company at some decent scale: understanding our
contacts, users, accounts, usage, quotes, contracts, agreements, etc.

While a number of awesome vertical tools have emerged to solve particular pain
points (like authorization, metering, billing, or SOC2 compliance), fast-growing
companies have a large "back office" surface area to maintain and very little
go-to-market (GTM) tooling suitable for omni-channel cloud motions. Inevitably, each tool
needs foundational, trusted data upon which to act, creating a competing "system
of record" environment. The emergence of AI agents makes this even more
clear.

As we set out to build [Datum Cloud](https://www.datum.net) (an infrastructure
cloud optimized for network and data sensitive workloads), we were driven to
help a new class of service providers gain hyperscaler advantages. We decided
that instead of simply using the lessons we'd learned over the years to build
our own kick-butt back office, we should make it available to others. Et voila!

## Quick Start

Get Milo running locally in under 5 minutes:

```bash
# Prerequisites: Docker, Kind, kubectl, and Task installed
git clone https://github.com/milo-os/milo.git
cd milo

# Enable remote task files to be used
export TASK_X_REMOTE_TASKFILES=1
task dev:setup
```

This deploys a complete Milo environment with API server, storage, and
controllers. Access it with:

```bash
export KUBECONFIG=.milo/kubeconfig
kubectl get organizations
```

📚 **[Full setup guide →](docs/getting-started.md)**
📖 **[API documentation →](docs/api/)**
🧱 **[Manual migrations →](docs/migrations/README.md)**

## What We Prefer Not to Build

Projects with such a wide surface area can engender a "build everything"
mindset. While our vision calls for a pretty comprehensive approach, there are a
number of capabilities that are either commoditized or serviced by existing
scaled vendors. Here are some examples:

- Email sending can be provided by Twilio, Resend, etc.
- Authentication can be provided by Zitadel, Clerk, Auth0, Descope, etc.
- General automation can be provided by Zapier, Workato, Make, etc
- Product analytics and visualization can be provided by PostHog, Grafana, etc.
- User enrichment can be provided by Clay, Apollo, Clearbit, etc.
- Payments can be provided by Stripe, Adyen, etc.
- Tax and financial compliance can be provided by Avalara, NetSuite, etc.

## What's Built Today

There are a few big "System of Record" buckets to which we think folks should
have programmatic access, namely: contacts, accounts, products, vendors, and
assets. Most of what's below lives in this repo; some capabilities ship as
separate services in the [milo-os](https://github.com/milo-os) org. Everything
is alpha and its APIs may change.

System of record:

- Customers: Organizations, projects, and memberships with invitations and
  project suspension workflows.
- Identity & Access: Users, groups, roles, policy bindings, service accounts,
  and passkeys, with authentication via
  [Zitadel](https://github.com/milo-os/zitadel-provider) and authorization via
  [OpenFGA](https://github.com/milo-os/openfga-provider).
- Staff Management: Platform access approvals and invitations as the source of
  truth for staff RBAC.
- Vendors: A vendor registry that publishes a public subprocessor list
  ([compliance](https://github.com/milo-os/compliance)), synced from
  [Ramp](https://github.com/milo-os/ramp-provider).
- Contacts: Contacts and contact groups with auto-enrollment, opt-in/opt-out,
  and email broadcasts via [Resend](https://github.com/milo-os/resend-provider)
  and [Loops](https://github.com/milo-os/loops-provider).
- Audit Logs: Searchable audit logs and a plain-English activity feed across
  every resource ([activity](https://github.com/milo-os/activity),
  [search](https://github.com/milo-os/search)).

Product experience:

- Product Catalog: A registry of every service that billing, quota, and the
  portal read from ([service-catalog](https://github.com/milo-os/service-catalog)).
- Entitlements & Quotas: Feature access, tiering, and quota enforcement per
  organization and project.
- Pricing: Price lists, metered and fixed prices, versioned offers, discounts,
  and credits ([billing](https://github.com/milo-os/billing)).
- Agreements: Versioned AuP, ToS, and other documents with recorded
  click-through acceptance.
- Fraud & Abuse: Sign-up risk scoring with MaxMind and reCAPTCHA, plus
  enforcement policies ([fraud](https://github.com/milo-os/fraud)).
- Feedback: Public roadmap, votes, changelog, and security reports
  ([feedback](https://github.com/milo-os/feedback)).

Go-to-market:

- Billing: Billing accounts, payment methods, and invoices, with
  [Stripe](https://github.com/milo-os/stripe-provider) as the reference
  payment provider.
- Usage Metering: A usage pipeline and meter definitions, invoiced via
  [OpenMeter](https://github.com/milo-os/openmeter-provider) or
  [Amberflo](https://github.com/milo-os/amberflo-provider).
- Payment Terms: Invoice terms and sponsored access, with an application and
  approval flow and purchase order numbers printed on invoices.
- Contracts: Setup fees, fixed-term pricing, contract start dates, and
  first-invoice previews.
- Product Analytics: Platform activity turned into analytics events via
  [RudderStack](https://github.com/milo-os/rudderstack-provider).

## What's Planned

We see integrated commercial functionality as the big unlock for scale. Here are
some areas we're working on or planning:

- Operator Portal: Hosted admin panel for a "single pane of glass" business
  view.
- CRM: Companies, people, and opportunities, with sales-led organization
  onboarding ([crm](https://github.com/milo-os/crm), in progress).
- Parent Accounts: Account hierarchies for resellers and enterprises.
- Billing Ledger: Account statements and a two-sided ledger of invoices,
  payments, credits, and refunds.
- Contract Renewals: Renewal handling for term contracts.
- Offline Agreements: Recording signed MSAs, NDAs, and other offline
  agreements.
- Privacy: GDPR policy management with sub-processor change notifications.
- Quoting: Generate and manage quotes for streamlined sales engagements.
- Order Management: A workflow for contract and order lifecycle management.
- Purchase Orders: An API to support end user procurement tracking.
- Deal Rooms: Hosted trust centers for quotes, policies, & agreements.
