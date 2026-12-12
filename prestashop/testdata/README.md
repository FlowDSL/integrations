Made-up PrestaShop Webservice data in the shape the Webservice sends with
`output_format=JSON` (values as strings, multilingual fields as
`[{"id":"1","value":"…"}]`), and the key's resource list as XML. No real shop,
customer or key. The shape follows PrestaShop's docs and source, read
2026-12-11: devdocs.prestashop-project.org/9/webservice/ (getting started,
additional list parameters, testing access) and classes/webservice/
WebserviceRequest.php and WebserviceOutputJSON.php on github.com/PrestaShop.
`fake_test.go` serves it with the filters, display, sort, limit and id_shop
rules those pages describe. Records carry `_shop` (the shop they belong to),
which the fake reads and never sends.
