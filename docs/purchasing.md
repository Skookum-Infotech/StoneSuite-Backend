# Purchasing

StoneSuite's purchasing documents mirror the sales side: a Requisition can
become a Purchase Order, a received Purchase Order can become a Vendor Bill,
and Vendor Payments and Vendor Credits settle what you owe a vendor. Each
document type lives under the Purchases section of the sidebar.

## Vendors

A Vendor is a supplier you buy materials or services from, created from
Purchases → Vendors → New Vendor. A vendor's status is Active, On Hold, or
Inactive — only an Active vendor can be picked when creating a requisition,
purchase order, or other purchasing document, so put a vendor On Hold or
make them Inactive when you want to stop new purchasing activity with them
without deleting their record.

A vendor's Transactions tab lists the requisitions, purchase orders, item
receipts, vendor bills, vendor payments and vendor credits for that vendor,
newest first, with a summary above the list. You see only the kinds of record
you have permission to read, and if your access to a kind is limited to your
own records you see only those you own, so the figures can be partial. The
list can be narrowed by type, status, date range, document number, or to open
items only. Long lists load a page at a time.

What counts as open: a requisition that is still a draft, awaiting approval or
approved; a purchase order that is not closed or cancelled; an item receipt
that is pending or partially received; a vendor bill that is approved,
partially paid or overdue and still has a balance; a vendor payment that is
not void and still has an unapplied amount; and an approved vendor credit with
an unapplied amount. Voided, cancelled, closed and fully settled documents are
never open. A vendor bill is overdue when it is open and either past its due
date or marked overdue.

The summary shows the open balance on vendor bills, the overdue amount,
credits not yet applied (unapplied vendor payments plus unapplied vendor
credits), what you paid the vendor in the last 12 months (approved, scheduled
or sent vendor payments plus payments recorded directly on a bill), and the
date of the latest activity. Amounts are added up as entered, without
converting between currencies, so a vendor you deal with in more than one
currency shows a mixed total. A figure is left blank when you cannot read the
records behind it.

### Purchase order progress, aging, scheduled payments and export

On a vendor's Transactions tab you can open a purchase order's progress view
to follow it from order to payment. It shows the item receipts, vendor bills
and vendor payments linked to that order and where it stands: Not Received,
Partially Received, Received, Billed, or Paid. You only see the linked
documents you have permission to read, and the view tells you how many others
exist without showing their details. If some bills are hidden from you, the
progress stops at Received instead of showing Billed or Paid.

The aging bar splits the vendor's open bill balance by how long it is past due:
Current (not yet due), 1-30 days, 31-60 days, and 61 days or more. The four
parts add up to the open balance in the summary. It appears only if you can
read vendor bills.

The summary also shows vendor payments with the status Scheduled: their total
amount and how many there are. A short list beneath shows the next scheduled
payments with their number, scheduled date and amount. Scheduled means the
payment is set up for a future date; it does not promise when the payment
will actually be sent. You need permission to read vendor payments to see
these figures.

Use Export CSV to download the Transactions list as a spreadsheet file. The
export follows the filters you have applied and includes only the records you
may see. It is limited to 10,000 rows; if your filters match more, narrow them
(for example by date range or type) and export again. Exports are also
limited in how often you can run them, so wait a moment if you are asked to
try again.

## Requisitions

A Requisition is an internal request to purchase something, created from
Purchases → Requisitions → New Requisition. Its statuses are Draft, Pending
Approval, Approved, or Cancelled. Once Approved, it can be converted into a
Purchase Order with the Convert to Purchase Order button — a requisition can
only be converted once; converting again is not offered, since it's already
linked to the purchase order it produced.

## Purchase Orders

A Purchase Order is your order to a vendor, created from Purchases →
Purchase Orders → New Purchase Order (or by converting a requisition). Its
statuses are Draft, Pending Approval, Approved, Sent, Partially Received,
Received, Closed, or Cancelled. Once items start arriving you can use the
Receive Items action to record them (creating an Item Receipt), and once the
purchase order is Received or Closed you can use the Convert to Bill action
to create a Vendor Bill from it.

Each line picks an item from Inventory, and its Unit column shows what the
quantity is measured in — Each for a counted item, Sq ft or Sq m for stone sold
by area. Stone is priced per square foot (or square metre), so a slab item's
quantity is the total area you are buying. Because stone is usually ordered by
the bundle, a slab line also offers a slab estimate: enter how many slabs you
expect and their average size, and the quantity fills in for you (you can still
type it directly). The expected slab count is kept on the line so that
receiving can show, for example, "11 of about 12 slabs" — it is only a count to
check the delivery against, and the exact area is measured when the slabs
arrive.

An area line can also state the size of one slab — **Length** and **Width**,
both in the unit set on the inventory item (**Length / Width Unit**: mm, cm,
in, ft or m) — alongside its **Slabs** count (the same expected-slabs count
described above). With length and width filled in, the quantity is worked out
as length × width × slabs in the item's area unit rather than typed, so
120 × 60 in × 4 slabs is 200 sq ft; leave Slabs blank and one slab is
assumed. The line keeps the unit it was entered in. The same three columns appear on Requisition and Vendor Bill lines. A
Requisition's size and slab count carry onto the purchase order created from
it, and a Vendor Bill converted from an order carries them only when it bills
the line's full ordered quantity — a partial bill keeps just the billed
quantity.

A purchase order line also has a **Thickness** column, in the same unit as
Length and Width. It is optional and does not change the quantity; it is the
thickness the line's slabs are put on order with (see below). Picking an item
fills it in from the item's own thickness when the item has one.

**Sending the order puts its slabs on order.** When a purchase order is sent to
the vendor, every slab line that states a Length and Width gets one slab per
ordered slab in Inventory, each with a serial number made from the purchase
order number plus a running number (for example PORD-000012-001), the size
ordered, and the status **On Order**. A slab on order is not stock: it is not
counted as on hand and cannot be moved, cut, bundled, counted or transferred
until it arrives. A line with no size, or whose item is not a slab item, puts
nothing on order. If the order is cancelled or closed before its slabs arrive,
the ones still on order are written off.

## Item Receipts

An Item Receipt records goods physically received against a purchase order,
created from the Receive Items action on the purchase order (or from
Purchases → Item Receipts → New Item Receipt). Its statuses are Pending,
Partial, Received, or Void. A purchase order can be received in more than
one shipment, which is why Partial exists alongside Received — a purchase
order's own status reflects whether it's been fully or only partly
received.

Slabs that are already on order are received by ticking them. When you receive
against a sent purchase order, each slab line that put slabs on order lists
them under the item with a checkbox — serial number, size, and thickness. Tick
the slabs that arrived and choose the receiving location; each ticked slab has
its own optional bin (or set one bin for all the ticked ones at once). Saving the
receipt turns exactly those slabs from On Order into stock at that location: a
slab with a bin is **Available**, and a slab with no bin yet is **Received** —
in stock but not put away — until it is moved into a bin. Slabs you do not tick
stay on order for a later receipt. A slab whose line and item both left the thickness blank asks for
it when you tick it. The received quantity is worked out from the ticked slabs'
areas, so you don't type it.

Slab items with nothing on order are received slab by slab. For a purchase order line whose item is
tracked as individual slabs, the Item Receipt asks for a receiving location
and one row per physical slab — its length, width, and thickness in
millimetres, and optionally the bin it goes to. The received quantity for that
line is worked out from those slabs' areas, so you don't type it. Each slab is
given a serial number made from the purchase order number plus a running
number, shown on the form before you save. Saving the receipt adds those slabs
to Inventory; voiding the receipt takes them back out, as long as none of them
has since been used or moved.

To save typing a whole bundle by hand, use Paste from packing list above a
line's slabs: paste the length, width, and (optionally) thickness columns from
your supplier's packing list or spreadsheet, one slab per row, choose whether
the sizes are in millimetres, centimetres, or inches, and the slabs are added
for you. A trailing lot or bundle label on a row is picked up too. The preview
shows what was read, and any rows that could not be read are listed and
skipped. Set lot / block for all fills the same lot or block ID onto every slab
on the line in one step.

## Vendor Bills

A Vendor Bill is the vendor's invoice to you, created from Purchases →
Vendor Bills → New Vendor Bill (or by converting a received purchase order).
Its statuses are Draft, Pending Approval, Approved, Partially Paid, Overdue,
Paid, or Void — the same progression an Invoice you send to your own
customers follows, just on the vendor side. Vendor Payments and Vendor
Credits are applied against a bill to move it toward Paid.

### Due-date reminders

The owner of an approved vendor bill gets an email, and an in-app
notification that opens the bill, three days before the due date and again on the
due date. If the bill has no owner (or the owner is no longer an active user), every
approver of vendor bills who can still act gets the reminder instead.
Several bills on the same morning arrive as one reminder, listing each bill's
vendor, the balance still owed and how many days remain.

- Only bills that are Approved, Partially Paid or Overdue are reminded. Drafts,
  bills waiting for approval, Paid and Void bills are not.
- A bill whose payment has been started (Payment Initiated) is dropped, since
  the money is already on its way. A balance fully covered by vendor credits is
  dropped too.
- If you change the due date, the reminder follows the new date. A bill with no
  due date is never reminded.
- Reminders go out between 8:00 and 6:00 in your workspace's time zone, and
  only to people with an active account and an email address. A bill with
  nobody to tell is skipped and shown that way in the delivery log.
- Reminders stop when the bill is paid, voided, or its payment is started.
- An admin can turn this off under Automation → Rules ("Vendor bill due
  reminders").

## Create a purchase order or vendor bill from a document

When your workspace has it turned on, Purchases → Purchase Orders and
Purchases → Vendor Bills each have an Upload button. Pick a PDF or Word file
(up to 10 MB and 20 pages), or drag it onto the page. StoneSuite reads the
document, matches the vendor and items to your records, and opens the new
form already filled in. Nothing is saved until you review it and press Save.
You need permission to create that kind of document, and the button is greyed
out when AI features are off for your workspace. Scanned images and
password-protected files can't be read; enter those manually.

On a purchase order you can upload a vendor's quote or proforma, a purchase
order from another system, or a builder's fillable countertop order form. The
document's own number is kept as the reference number. A builder's order form
has no prices, so set the price on each line, and pick the vendor yourself.
The builder is added to the notes, not used as the vendor.

On a vendor bill, upload the vendor's invoice. The vendor, invoice number,
invoice date, terms and lines come from the document. If the bill shows no due
date but its terms are Net 30 (or another Net term), the due date is worked out
from the invoice date and marked Needs review.

- The vendor is suggested from the document. Always check the suggestion; when
  you correct it, StoneSuite remembers it for the next document from that vendor.
- If the bill mentions one of your purchase order numbers, StoneSuite links the
  bill to that order when it belongs to the same vendor and has received items
  that haven't been billed yet. Your bill's lines and prices still come from the
  vendor's invoice, and each line you link is billed against the matching
  received item. If you can't view that purchase order, or it can't be linked,
  you'll see a short reason instead and the bill is created without the link.
- If a bill with the same vendor and invoice number already exists, you'll see
  a duplicate warning and the bill is not saved. Choose Create anyway only when
  you are sure it is a different bill. The same check applies to bills entered
  by hand.
- On a purchase order, a warning appears when another order from that vendor
  has the same reference number; you can still save.

Documents waiting for review appear under Pending documents on the list for
24 hours.

### When the vendor or an item isn't in your records yet

If the document names a vendor or an item StoneSuite can't find, the review
screen shows a "Create vendor" or "Create item" suggestion next to it. Nothing
is created until you choose it: open the suggestion, check the details taken
from the document, and press Confirm. The new record is then selected on the
form for you. You need permission to create vendors or items to confirm one;
without it the suggestion is greyed out with the reason. A suggestion expires
after a few minutes and can simply be proposed again. If the record turns out
to exist already, the suggestion tells you so and the matches refresh. Account
or card numbers in a document are hidden and never copied into a new record.

## Vendor Payments

A Vendor Payment records money you've paid to a vendor, created from
Purchases → Vendor Payments → New Vendor Payment. When creating one, you can
optionally apply it to the vendor's open bills so those bills move toward
Paid. Its statuses are Draft, Pending Approval, Approved, Scheduled, Sent, or
Void — Scheduled covers a payment that's been approved but is set to go out
on a future date. On its scheduled date (in your company's time zone, set on
the company profile) a Scheduled payment moves to Sent automatically when the daily
scheduler runs (around 8 AM US Central); you can still mark it Sent by hand earlier.

A vendor payment that is in your accounts can't be deleted. Void it first,
which puts the money back, then delete it.

## Vendor Credits

A Vendor Credit records a credit a vendor has issued you — for a return or
an adjustment — created from Purchases → Vendor Credits → New Vendor Credit.
Its statuses are Draft, Approved, Applied, or Void; Applied means the credit
has been used against a vendor bill, the same way a Credit Memo is applied
against a customer invoice.

Approving a vendor credit lowers your costs on the Profit & Loss report, and
voiding or deleting it reverses that. If the accounting period for the credit's
date is closed, it can't be approved until you reopen the period or change the
date.

## Expenses

An Expense records a business cost — created from Purchases → Expenses → New
Expense — and tracked separately from your Vendor Bills. It's the right
place for a cost that isn't a bill from a vendor you set up in StoneSuite,
like a reimbursable purchase an employee made themselves. See
`accounting.md` for expense statuses and approval.

## Approvals

Requisitions, purchase orders, vendor bills, and vendor payments can each
have approvers configured on their workflow (Configure → Workflows). When
approvers are set, a record waits in Pending Approval until every configured
approver signs off before it can move forward — for example, a requisition
can't be converted into a purchase order until it clears its own approval,
since only an Approved requisition offers the Convert to Purchase Order
button. See `administration.md` for how approval chains are set up.

## Emailing and exporting purchasing documents

Vendor Bills, Vendor Credits, and Vendor Payments each have a Send action in
their Quick Actions panel to email the document as a PDF to the vendor.
A Purchase Order is emailed with the Send to Vendor button at the top of the
page: it marks the order Sent and emails the PDF to the vendor in one step
(using the vendor's contact email), and is refused if the vendor has no email
on file. There is no separate email action for it in Quick Actions.
Every purchasing document type — Vendors, Requisitions, Purchase Orders,
Item Receipts, Vendor Bills, Vendor Payments, Vendor Credits, and Expenses —
has an Export PDF action to download a copy.
