// SPDX-License-Identifier: MIT
pragma solidity 0.8.36;

import {ERC20} from "@openzeppelin/contracts/token/ERC20/ERC20.sol";
import {AccessControl} from "@openzeppelin/contracts/access/AccessControl.sol";
import {Policy} from "./Policy.sol";

/// Synthetic cash. One unit is one cent and there is nothing smaller.
contract TestCash is ERC20, AccessControl {
    bytes32 public constant ISSUER = keccak256("ISSUER");
    Policy public immutable policy;
    uint256 public immutable issuanceLimit;
    /// Lifetime issuance: redeeming does not free room under the limit.
    uint256 public totalIssued;

    event Issued(address indexed to, uint256 cents);
    event Redeemed(address indexed from, uint256 cents);

    error IssuanceLimit(uint256 requested, uint256 available);
    error BadLimit();
    error ZeroAmount();

    constructor(address admin, address issuer, Policy policy_, uint256 limit) ERC20("Test cash", "tCENT") {
        // The service keeps balances in signed 64-bit integers.
        if (limit == 0 || limit > uint64(type(int64).max)) revert BadLimit();
        policy = policy_;
        issuanceLimit = limit;
        _grantRole(DEFAULT_ADMIN_ROLE, admin);
        _grantRole(ISSUER, issuer);
    }

    function decimals() public pure override returns (uint8) {
        return 0;
    }

    function issue(address to, uint256 cents) external onlyRole(ISSUER) {
        if (cents == 0) revert ZeroAmount();
        uint256 room = issuanceLimit - totalIssued;
        if (cents > room) revert IssuanceLimit(cents, room);
        totalIssued += cents;
        _mint(to, cents);
        emit Issued(to, cents);
    }

    /// Only the holder can redeem, and only their own cash.
    function redeem(uint256 cents) external {
        if (cents == 0) revert ZeroAmount();
        _burn(msg.sender, cents);
        emit Redeemed(msg.sender, cents);
    }

    function _update(address from, address to, uint256 value) internal override {
        policy.check(msg.sender, from, to);
        super._update(from, to, value);
    }
}
