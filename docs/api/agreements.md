# API Reference

Packages:

- [agreements.miloapis.com/v1alpha1](#agreementsmiloapiscomv1alpha1)

# agreements.miloapis.com/v1alpha1

Resource Types:

- [DocumentAcceptance](#documentacceptance)

- [DocumentRevision](#documentrevision)

- [Document](#document)




## DocumentAcceptance
<sup><sup>[↩ Parent](#agreementsmiloapiscomv1alpha1 )</sup></sup>






DocumentAcceptance records one user accepting one DocumentRevision, on
their own behalf or for an organization. It can't be changed or deleted
after creation.

In the user and organization contexts, callers see and create only
acceptances whose spec.accepterRef.name is their own user ID.

<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
      <td><b>apiVersion</b></td>
      <td>string</td>
      <td>agreements.miloapis.com/v1alpha1</td>
      <td>true</td>
      </tr>
      <tr>
      <td><b>kind</b></td>
      <td>string</td>
      <td>DocumentAcceptance</td>
      <td>true</td>
      </tr>
      <tr>
      <td><b><a href="https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.27/#objectmeta-v1-meta">metadata</a></b></td>
      <td>object</td>
      <td>Refer to the Kubernetes API documentation for the fields of the `metadata` field.</td>
      <td>true</td>
      </tr><tr>
        <td><b><a href="#documentacceptancespec">spec</a></b></td>
        <td>object</td>
        <td>
          DocumentAcceptanceSpec is the frozen record of an acceptance.

accepterRef, acceptedAt, and documentRevisionRef.contentHash are optional
in requests because the server fills them in, but every stored acceptance
has them.<br/>
          <br/>
            <i>Validations</i>:<li>self == oldSelf: spec is immutable</li><li>has(self.accepterRef): accepterRef is required</li><li>has(self.acceptedAt): acceptedAt is required</li><li>has(self.documentRevisionRef.contentHash): documentRevisionRef.contentHash is required</li><li>!has(self.accepterRef) || self.subjectRef.kind != 'User' || self.subjectRef.name == self.accepterRef.name: a user can accept only on their own behalf: when subjectRef is a User, it must name the accepter</li>
        </td>
        <td>false</td>
      </tr></tbody>
</table>


### DocumentAcceptance.spec
<sup><sup>[↩ Parent](#documentacceptance)</sup></sup>



DocumentAcceptanceSpec is the frozen record of an acceptance.

accepterRef, acceptedAt, and documentRevisionRef.contentHash are optional
in requests because the server fills them in, but every stored acceptance
has them.

<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
        <td><b><a href="#documentacceptancespeccontext">context</a></b></td>
        <td>object</td>
        <td>
          Context describes how the acceptance was made. The values are reported
by the caller.<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b><a href="#documentacceptancespecdocumentrevisionref">documentRevisionRef</a></b></td>
        <td>object</td>
        <td>
          DocumentRevisionRef identifies the revision accepted, down to the hash
of its text.<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b><a href="#documentacceptancespecsignature">signature</a></b></td>
        <td>object</td>
        <td>
          Signature is the form the user's agreement took.<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b><a href="#documentacceptancespecsubjectref">subjectRef</a></b></td>
        <td>object</td>
        <td>
          SubjectRef is the user or organization the acceptance is on behalf of.
In the user and organization contexts, only a user who holds the
organization's owner role may accept on an organization's behalf. A
platform-context caller may name any existing user as the accepter.<br/>
          <br/>
            <i>Validations</i>:<li>(self.apiGroup == 'iam.miloapis.com' && self.kind == 'User') || (self.apiGroup == 'resourcemanager.miloapis.com' && self.kind == 'Organization'): subject must be an iam.miloapis.com/User or a resourcemanager.miloapis.com/Organization</li>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>acceptedAt</b></td>
        <td>string</td>
        <td>
          AcceptedAt is when the server recorded the acceptance. The server
always sets it and overwrites any value the client sends.<br/>
          <br/>
            <i>Format</i>: date-time<br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b><a href="#documentacceptancespecaccepterref">accepterRef</a></b></td>
        <td>object</td>
        <td>
          AccepterRef is the user who accepted. The server fills it in from the
request when it is omitted.<br/>
        </td>
        <td>false</td>
      </tr></tbody>
</table>


### DocumentAcceptance.spec.context
<sup><sup>[↩ Parent](#documentacceptancespec)</sup></sup>



Context describes how the acceptance was made. The values are reported
by the caller.

<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
        <td><b>method</b></td>
        <td>enum</td>
        <td>
          Method is how the user reached the acceptance.<br/>
          <br/>
            <i>Enum</i>: Web, CLI, API<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>ipAddress</b></td>
        <td>string</td>
        <td>
          IPAddress is the end user's IP address as the client saw it.<br/>
          <br/>
            <i>Validations</i>:<li>isIP(self): ipAddress must be an IPv4 or IPv6 address</li>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b>language</b></td>
        <td>string</td>
        <td>
          Language is the language the document was shown in, as a BCP 47 tag
such as en-US.<br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b>userAgent</b></td>
        <td>string</td>
        <td>
          UserAgent is the end user's user agent as the client saw it.<br/>
        </td>
        <td>false</td>
      </tr></tbody>
</table>


### DocumentAcceptance.spec.documentRevisionRef
<sup><sup>[↩ Parent](#documentacceptancespec)</sup></sup>



DocumentRevisionRef identifies the revision accepted, down to the hash
of its text.

<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
        <td><b>name</b></td>
        <td>string</td>
        <td>
          Name is the name of the DocumentRevision.<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>version</b></td>
        <td>string</td>
        <td>
          Version is the revision's version, which must match the revision.<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>contentHash</b></td>
        <td>string</td>
        <td>
          ContentHash is SHA-256 of the text the user saw, written as
sha256:<hex>. It must match the revision's content. The server fills
it in when it is omitted.<br/>
        </td>
        <td>false</td>
      </tr></tbody>
</table>


### DocumentAcceptance.spec.signature
<sup><sup>[↩ Parent](#documentacceptancespec)</sup></sup>



Signature is the form the user's agreement took.

<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
        <td><b>type</b></td>
        <td>enum</td>
        <td>
          Type is the kind of signature.<br/>
          <br/>
            <i>Enum</i>: Checkbox<br/>
        </td>
        <td>true</td>
      </tr></tbody>
</table>


### DocumentAcceptance.spec.subjectRef
<sup><sup>[↩ Parent](#documentacceptancespec)</sup></sup>



SubjectRef is the user or organization the acceptance is on behalf of.
In the user and organization contexts, only a user who holds the
organization's owner role may accept on an organization's behalf. A
platform-context caller may name any existing user as the accepter.

<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
        <td><b>apiGroup</b></td>
        <td>enum</td>
        <td>
          APIGroup is the subject's API group.<br/>
          <br/>
            <i>Enum</i>: iam.miloapis.com, resourcemanager.miloapis.com<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>kind</b></td>
        <td>enum</td>
        <td>
          Kind is the subject's kind.<br/>
          <br/>
            <i>Enum</i>: User, Organization<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>name</b></td>
        <td>string</td>
        <td>
          Name is the subject's name.<br/>
        </td>
        <td>true</td>
      </tr></tbody>
</table>


### DocumentAcceptance.spec.accepterRef
<sup><sup>[↩ Parent](#documentacceptancespec)</sup></sup>



AccepterRef is the user who accepted. The server fills it in from the
request when it is omitted.

<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
        <td><b>apiGroup</b></td>
        <td>enum</td>
        <td>
          APIGroup is the accepter's API group.<br/>
          <br/>
            <i>Enum</i>: iam.miloapis.com<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>kind</b></td>
        <td>enum</td>
        <td>
          Kind is the accepter's kind.<br/>
          <br/>
            <i>Enum</i>: User<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>name</b></td>
        <td>string</td>
        <td>
          Name is the accepter's user ID.<br/>
        </td>
        <td>true</td>
      </tr></tbody>
</table>

## DocumentRevision
<sup><sup>[↩ Parent](#agreementsmiloapiscomv1alpha1 )</sup></sup>






DocumentRevision freezes one version of a Document's text. Its spec can't
change after creation, and it can't be deleted: acceptances point to it as
the text the user saw. To replace a mistaken revision, publish a higher
version whose effectiveDate is no later than the mistaken one's.

A revision whose spec.restricted is true is hidden from every caller that
isn't allowed get on the documentrevisions/hidden subresource.
The name must be the document name, a dash, and the version with its dots
replaced by dashes, for example terms-of-service-v2-0-0, so the API server
stores at most one revision per document and version.

<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
      <td><b>apiVersion</b></td>
      <td>string</td>
      <td>agreements.miloapis.com/v1alpha1</td>
      <td>true</td>
      </tr>
      <tr>
      <td><b>kind</b></td>
      <td>string</td>
      <td>DocumentRevision</td>
      <td>true</td>
      </tr>
      <tr>
      <td><b><a href="https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.27/#objectmeta-v1-meta">metadata</a></b></td>
      <td>object</td>
      <td>Refer to the Kubernetes API documentation for the fields of the `metadata` field.</td>
      <td>true</td>
      </tr><tr>
        <td><b><a href="#documentrevisionspec">spec</a></b></td>
        <td>object</td>
        <td>
          DocumentRevisionSpec defines one version of a document's text, and who may
accept it on whose behalf.<br/>
          <br/>
            <i>Validations</i>:<li>self == oldSelf: spec is immutable</li>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b><a href="#documentrevisionstatus">status</a></b></td>
        <td>object</td>
        <td>
          DocumentRevisionStatus defines the observed state of DocumentRevision.<br/>
        </td>
        <td>false</td>
      </tr></tbody>
</table>


### DocumentRevision.spec
<sup><sup>[↩ Parent](#documentrevision)</sup></sup>



DocumentRevisionSpec defines one version of a document's text, and who may
accept it on whose behalf.

<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
        <td><b><a href="#documentrevisionspeccontent">content</a></b></td>
        <td>object</td>
        <td>
          Content is the revision's text.<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b><a href="#documentrevisionspecdocumentref">documentRef</a></b></td>
        <td>object</td>
        <td>
          DocumentRef names the Document this revision belongs to.<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>effectiveDate</b></td>
        <td>string</td>
        <td>
          EffectiveDate is when the revision takes effect. Users may accept it
from the moment it is created.<br/>
          <br/>
            <i>Format</i>: date-time<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b><a href="#documentrevisionspecexpectedaccepterkindsindex">expectedAccepterKinds</a></b></td>
        <td>[]object</td>
        <td>
          ExpectedAccepterKinds lists the kinds that may accept the revision.<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b><a href="#documentrevisionspecexpectedsubjectkindsindex">expectedSubjectKinds</a></b></td>
        <td>[]object</td>
        <td>
          ExpectedSubjectKinds lists the kinds an acceptance may be on behalf of.
It also decides whose TermsAccepted condition the document counts
toward: a document that requires acceptance counts for a User or an
Organization only when its current revision lists that subject's kind.
For example, Terms that bind the customer list Organization, and a
Privacy Policy each person accepts lists User.<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>version</b></td>
        <td>string</td>
        <td>
          Version is this revision's semantic version. It must be higher than the
version of every earlier revision of the same document.<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>changesSummary</b></td>
        <td>string</td>
        <td>
          ChangesSummary tells users what changed since the previous revision.<br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b>restricted</b></td>
        <td>boolean</td>
        <td>
          Restricted hides the revision from callers that aren't allowed get on
the documentrevisions/hidden subresource. The server copies it from the
Document at creation. Clients should leave it unset.<br/>
        </td>
        <td>false</td>
      </tr></tbody>
</table>


### DocumentRevision.spec.content
<sup><sup>[↩ Parent](#documentrevisionspec)</sup></sup>



Content is the revision's text.

<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
        <td><b>data</b></td>
        <td>string</td>
        <td>
          Data is the text, exactly as users see it. The content hash covers
these bytes with no normalization.<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>format</b></td>
        <td>enum</td>
        <td>
          Format is the markup the text is written in.<br/>
          <br/>
            <i>Enum</i>: Markdown, HTML<br/>
        </td>
        <td>true</td>
      </tr></tbody>
</table>


### DocumentRevision.spec.documentRef
<sup><sup>[↩ Parent](#documentrevisionspec)</sup></sup>



DocumentRef names the Document this revision belongs to.

<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
        <td><b>name</b></td>
        <td>string</td>
        <td>
          Name is the name of the Document.<br/>
        </td>
        <td>true</td>
      </tr></tbody>
</table>


### DocumentRevision.spec.expectedAccepterKinds[index]
<sup><sup>[↩ Parent](#documentrevisionspec)</sup></sup>



AccepterKind is a kind that may accept a revision.

<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
        <td><b>apiGroup</b></td>
        <td>enum</td>
        <td>
          APIGroup is the kind's API group.<br/>
          <br/>
            <i>Enum</i>: iam.miloapis.com<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>kind</b></td>
        <td>enum</td>
        <td>
          Kind is the kind's name.<br/>
          <br/>
            <i>Enum</i>: User<br/>
        </td>
        <td>true</td>
      </tr></tbody>
</table>


### DocumentRevision.spec.expectedSubjectKinds[index]
<sup><sup>[↩ Parent](#documentrevisionspec)</sup></sup>



SubjectKind is a kind an acceptance may be on behalf of.

<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
        <td><b>apiGroup</b></td>
        <td>enum</td>
        <td>
          APIGroup is the kind's API group.<br/>
          <br/>
            <i>Enum</i>: iam.miloapis.com, resourcemanager.miloapis.com<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>kind</b></td>
        <td>enum</td>
        <td>
          Kind is the kind's name.<br/>
          <br/>
            <i>Enum</i>: User, Organization<br/>
        </td>
        <td>true</td>
      </tr></tbody>
</table>


### DocumentRevision.status
<sup><sup>[↩ Parent](#documentrevision)</sup></sup>



DocumentRevisionStatus defines the observed state of DocumentRevision.

<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
        <td><b><a href="#documentrevisionstatusconditionsindex">conditions</a></b></td>
        <td>[]object</td>
        <td>
          Conditions represent the latest available observations of the
revision's state.<br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b>contentHash</b></td>
        <td>string</td>
        <td>
          ContentHash is SHA-256 over spec.content.data, written as
sha256:<hex>.<br/>
        </td>
        <td>false</td>
      </tr></tbody>
</table>


### DocumentRevision.status.conditions[index]
<sup><sup>[↩ Parent](#documentrevisionstatus)</sup></sup>



Condition contains details for one aspect of the current state of this API Resource.

<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
        <td><b>lastTransitionTime</b></td>
        <td>string</td>
        <td>
          lastTransitionTime is the last time the condition transitioned from one status to another.
This should be when the underlying condition changed.  If that is not known, then using the time when the API field changed is acceptable.<br/>
          <br/>
            <i>Format</i>: date-time<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>message</b></td>
        <td>string</td>
        <td>
          message is a human readable message indicating details about the transition.
This may be an empty string.<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>reason</b></td>
        <td>string</td>
        <td>
          reason contains a programmatic identifier indicating the reason for the condition's last transition.
Producers of specific condition types may define expected values and meanings for this field,
and whether the values are considered a guaranteed API.
The value should be a CamelCase string.
This field may not be empty.<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>status</b></td>
        <td>enum</td>
        <td>
          status of the condition, one of True, False, Unknown.<br/>
          <br/>
            <i>Enum</i>: True, False, Unknown<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>type</b></td>
        <td>string</td>
        <td>
          type of condition in CamelCase or in foo.example.com/CamelCase.<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>observedGeneration</b></td>
        <td>integer</td>
        <td>
          observedGeneration represents the .metadata.generation that the condition was set based upon.
For instance, if .metadata.generation is currently 12, but the .status.conditions[x].observedGeneration is 9, the condition is out of date
with respect to the current state of the instance.<br/>
          <br/>
            <i>Format</i>: int64<br/>
            <i>Minimum</i>: 0<br/>
        </td>
        <td>false</td>
      </tr></tbody>
</table>

## Document
<sup><sup>[↩ Parent](#agreementsmiloapiscomv1alpha1 )</sup></sup>






Document names an agreement, such as the Terms of Service or the Privacy
Policy. Its text lives in DocumentRevisions; the Document points to the
revision currently in effect.

A Document whose spec.restricted is true is hidden from every caller that
isn't allowed get on the documents/hidden subresource.

<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
      <td><b>apiVersion</b></td>
      <td>string</td>
      <td>agreements.miloapis.com/v1alpha1</td>
      <td>true</td>
      </tr>
      <tr>
      <td><b>kind</b></td>
      <td>string</td>
      <td>Document</td>
      <td>true</td>
      </tr>
      <tr>
      <td><b><a href="https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.27/#objectmeta-v1-meta">metadata</a></b></td>
      <td>object</td>
      <td>Refer to the Kubernetes API documentation for the fields of the `metadata` field.</td>
      <td>true</td>
      </tr><tr>
        <td><b><a href="#documentspec">spec</a></b></td>
        <td>object</td>
        <td>
          DocumentSpec defines the desired state of Document. Only title and
description can change after creation.<br/>
          <br/>
            <i>Validations</i>:<li>self.documentType == oldSelf.documentType: documentType is immutable</li><li>has(self.category) == has(oldSelf.category) && (!has(self.category) || self.category == oldSelf.category): category is immutable</li><li>has(self.jurisdiction) == has(oldSelf.jurisdiction) && (!has(self.jurisdiction) || self.jurisdiction == oldSelf.jurisdiction): jurisdiction is immutable</li><li>(has(self.requiresAcceptance) && self.requiresAcceptance) == (has(oldSelf.requiresAcceptance) && oldSelf.requiresAcceptance): requiresAcceptance is immutable</li><li>has(self.appliesTo) == has(oldSelf.appliesTo) && (!has(self.appliesTo) || self.appliesTo == oldSelf.appliesTo): appliesTo is immutable</li><li>has(self.supersedes) == has(oldSelf.supersedes) && (!has(self.supersedes) || self.supersedes == oldSelf.supersedes): supersedes is immutable</li><li>(has(self.restricted) && self.restricted) == (has(self.appliesTo) && has(self.appliesTo.organizations) && size(self.appliesTo.organizations) > 0): restricted must be true exactly when appliesTo.organizations is set</li>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b><a href="#documentstatus">status</a></b></td>
        <td>object</td>
        <td>
          DocumentStatus defines the observed state of Document.<br/>
        </td>
        <td>false</td>
      </tr></tbody>
</table>


### Document.spec
<sup><sup>[↩ Parent](#document)</sup></sup>



DocumentSpec defines the desired state of Document. Only title and
description can change after creation.

<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
        <td><b>documentType</b></td>
        <td>string</td>
        <td>
          DocumentType groups documents of the same kind, for example
TermsOfService or PrivacyPolicy. It is free-form PascalCase.<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>title</b></td>
        <td>string</td>
        <td>
          Title is the human-readable name of the document.<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b><a href="#documentspecappliesto">appliesTo</a></b></td>
        <td>object</td>
        <td>
          AppliesTo limits the document to specific customers. When omitted, the
document applies to every customer.

Reserved for customer-specific agreements: v1 admission refuses a
non-empty value.<br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b>category</b></td>
        <td>string</td>
        <td>
          Category is a free-form grouping, for example Legal.<br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b>description</b></td>
        <td>string</td>
        <td>
          Description says briefly what the document covers.<br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b>jurisdiction</b></td>
        <td>string</td>
        <td>
          Jurisdiction is the legal jurisdiction the document is written for,
for example US.<br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b>requiresAcceptance</b></td>
        <td>boolean</td>
        <td>
          RequiresAcceptance makes the document count toward the TermsAccepted
condition of the users and organizations it applies to, limited to the
subject kinds its current revision lists in expectedSubjectKinds.<br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b>restricted</b></td>
        <td>boolean</td>
        <td>
          Restricted hides the document from callers that aren't allowed get on
the documents/hidden subresource. The server sets it: true exactly when
appliesTo lists organizations. Clients should leave it unset.<br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b><a href="#documentspecsupersedes">supersedes</a></b></td>
        <td>object</td>
        <td>
          Supersedes names the standard Document that this one replaces for the
organizations in appliesTo.

Reserved for customer-specific agreements: v1 admission refuses a
value.<br/>
        </td>
        <td>false</td>
      </tr></tbody>
</table>


### Document.spec.appliesTo
<sup><sup>[↩ Parent](#documentspec)</sup></sup>



AppliesTo limits the document to specific customers. When omitted, the
document applies to every customer.

Reserved for customer-specific agreements: v1 admission refuses a
non-empty value.

<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
        <td><b>organizations</b></td>
        <td>[]string</td>
        <td>
          Organizations lists the organizations the document applies to, by name.<br/>
        </td>
        <td>false</td>
      </tr></tbody>
</table>


### Document.spec.supersedes
<sup><sup>[↩ Parent](#documentspec)</sup></sup>



Supersedes names the standard Document that this one replaces for the
organizations in appliesTo.

Reserved for customer-specific agreements: v1 admission refuses a
value.

<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
        <td><b>name</b></td>
        <td>string</td>
        <td>
          Name is the name of the Document.<br/>
        </td>
        <td>true</td>
      </tr></tbody>
</table>


### Document.status
<sup><sup>[↩ Parent](#document)</sup></sup>



DocumentStatus defines the observed state of Document.

<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
        <td><b><a href="#documentstatusconditionsindex">conditions</a></b></td>
        <td>[]object</td>
        <td>
          Conditions represent the latest available observations of the
document's state.<br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b><a href="#documentstatuslatestrevisionref">latestRevisionRef</a></b></td>
        <td>object</td>
        <td>
          LatestRevisionRef points to the revision currently in effect: the
highest version whose effectiveDate has passed.<br/>
        </td>
        <td>false</td>
      </tr></tbody>
</table>


### Document.status.conditions[index]
<sup><sup>[↩ Parent](#documentstatus)</sup></sup>



Condition contains details for one aspect of the current state of this API Resource.

<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
        <td><b>lastTransitionTime</b></td>
        <td>string</td>
        <td>
          lastTransitionTime is the last time the condition transitioned from one status to another.
This should be when the underlying condition changed.  If that is not known, then using the time when the API field changed is acceptable.<br/>
          <br/>
            <i>Format</i>: date-time<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>message</b></td>
        <td>string</td>
        <td>
          message is a human readable message indicating details about the transition.
This may be an empty string.<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>reason</b></td>
        <td>string</td>
        <td>
          reason contains a programmatic identifier indicating the reason for the condition's last transition.
Producers of specific condition types may define expected values and meanings for this field,
and whether the values are considered a guaranteed API.
The value should be a CamelCase string.
This field may not be empty.<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>status</b></td>
        <td>enum</td>
        <td>
          status of the condition, one of True, False, Unknown.<br/>
          <br/>
            <i>Enum</i>: True, False, Unknown<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>type</b></td>
        <td>string</td>
        <td>
          type of condition in CamelCase or in foo.example.com/CamelCase.<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>observedGeneration</b></td>
        <td>integer</td>
        <td>
          observedGeneration represents the .metadata.generation that the condition was set based upon.
For instance, if .metadata.generation is currently 12, but the .status.conditions[x].observedGeneration is 9, the condition is out of date
with respect to the current state of the instance.<br/>
          <br/>
            <i>Format</i>: int64<br/>
            <i>Minimum</i>: 0<br/>
        </td>
        <td>false</td>
      </tr></tbody>
</table>


### Document.status.latestRevisionRef
<sup><sup>[↩ Parent](#documentstatus)</sup></sup>



LatestRevisionRef points to the revision currently in effect: the
highest version whose effectiveDate has passed.

<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
        <td><b>effectiveDate</b></td>
        <td>string</td>
        <td>
          EffectiveDate is when the revision took effect.<br/>
          <br/>
            <i>Format</i>: date-time<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>name</b></td>
        <td>string</td>
        <td>
          Name is the name of the DocumentRevision.<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>version</b></td>
        <td>string</td>
        <td>
          Version is the revision's version.<br/>
        </td>
        <td>true</td>
      </tr></tbody>
</table>
