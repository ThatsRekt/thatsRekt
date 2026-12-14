import { DonateAddress } from './DonateAddress'

/**
 * Donations go straight to thatsrekt.eth on any EVM chain.
 */
export function DonationOptions() {
  return (
    <>
      <section className="flex flex-col items-center space-y-3 text-center">
        <p className="text-xs uppercase tracking-widest text-neutral-700">
          [donation address]
        </p>
        <DonateAddress />
        <p className="max-w-md text-xs leading-relaxed text-neutral-700">
          Send directly to thatsrekt.eth, on any EVM chain.
          Ethereum, Base, Arbitrum, Optimism, Polygon, and so on. The ENS
          resolves to the same controlling address everywhere.
        </p>
      </section>
    </>
  )
}
