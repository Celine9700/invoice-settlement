// SPDX-License-Identifier: MIT
pragma solidity 0.8.36;

import {ERC721} from "@openzeppelin/contracts/token/ERC721/ERC721.sol";
import {AccessControl} from "@openzeppelin/contracts/access/AccessControl.sol";
import {Policy} from "./Policy.sol";

/// One token is one whole invoice. Only the opaque number is on chain.
contract InvoiceToken is ERC721, AccessControl {
    bytes32 public constant ISSUER = keccak256("ISSUER");
    Policy public immutable policy;
    uint256 public immutable issuanceLimit;
    uint256 public totalIssued;
    /// Stays true after redemption, so an invoice number is never reused.
    mapping(uint256 => bool) public everIssued;

    event Issued(address indexed to, uint256 indexed invoiceId);
    event Redeemed(address indexed from, uint256 indexed invoiceId);

    error IssuanceLimit();
    error AlreadyIssued(uint256 invoiceId);
    error NotHolder();

    constructor(address admin, address issuer, Policy policy_, uint256 limit) ERC721("Test invoice", "tINV") {
        policy = policy_;
        issuanceLimit = limit;
        _grantRole(DEFAULT_ADMIN_ROLE, admin);
        _grantRole(ISSUER, issuer);
    }

    function issue(address to, uint256 invoiceId) external onlyRole(ISSUER) {
        if (totalIssued >= issuanceLimit) revert IssuanceLimit();
        if (everIssued[invoiceId]) revert AlreadyIssued(invoiceId);
        everIssued[invoiceId] = true;
        totalIssued += 1;
        _mint(to, invoiceId);
        emit Issued(to, invoiceId);
    }

    /// Only the current holder can retire an invoice.
    function redeem(uint256 invoiceId) external {
        if (_requireOwned(invoiceId) != msg.sender) revert NotHolder();
        _burn(invoiceId);
        emit Redeemed(msg.sender, invoiceId);
    }

    function _update(address to, uint256 tokenId, address auth) internal override returns (address) {
        policy.check(msg.sender, _ownerOf(tokenId), to);
        return super._update(to, tokenId, auth);
    }

    function supportsInterface(bytes4 id) public view override(ERC721, AccessControl) returns (bool) {
        return super.supportsInterface(id);
    }
}
