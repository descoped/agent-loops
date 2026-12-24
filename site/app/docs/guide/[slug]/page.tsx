import type { Metadata } from 'next'
import { DocPage, docMetadata } from '../../../../components/doc-page'
import { site } from '../../../../lib/krantho'

// One page for each file in docs/guide; any other address is not found
export const dynamicParams = false

export async function generateStaticParams(): Promise<{ slug: string }[]> {
  return site.params('guide')
}

interface Props {
  params: Promise<{ slug: string }>
}

export async function generateMetadata({ params }: Props): Promise<Metadata> {
  return docMetadata('guide', (await params).slug)
}

export default async function Doc({ params }: Props): Promise<React.ReactElement> {
  return DocPage({ collection: 'guide', slug: (await params).slug })
}
