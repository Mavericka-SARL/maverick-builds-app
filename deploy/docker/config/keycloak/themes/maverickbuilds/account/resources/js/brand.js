// The account console ships a dark look and nothing that turns it on. The
// sign-in page is dark for everyone, so this page is too; css/brand.css then
// puts the product's colours over it, and only over it. With this script
// blocked the page is Keycloak's own light one, whole and readable.
document.documentElement.classList.add("pf-theme-dark");
